package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	dnsquerylog "github.com/jincaiw/GoDDI/internal/dns"
	"github.com/jincaiw/GoDDI/internal/dns/filter"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
	"github.com/jincaiw/GoDDI/internal/metrics"
	"github.com/miekg/dns"
)

// DNSHandler implements the dns.Handler interface.
type DNSHandler struct {
	server *Server
}

// ServeDNS handles incoming DNS requests through the full processing pipeline.
func (h *DNSHandler) ServeDNS(w dns.ResponseWriter, req *dns.Msg) {
	start := time.Now()

	// miekg/dns does not install a recover() around handler invocations, so a
	// single malformed message would otherwise take down the whole process.
	// Convert panics into SERVFAIL instead.
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("dns_handler: panic recovered",
				"panic", rec,
				"stack", string(debug.Stack()),
			)
			if req != nil && len(req.Question) > 0 {
				resp := new(dns.Msg)
				resp.SetRcode(req, dns.RcodeServerFailure)
				_ = h.writeResponse(w, req, resp)
			}
		}
	}()

	// Extract client IP and protocol.
	clientIP, clientPort := extractClientAddr(w)
	proto := w.RemoteAddr().Network()

	// Only process if there's at least one question.
	if len(req.Question) == 0 {
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeFormatError)
		if err := h.writeResponse(w, req, resp); err != nil {
			slog.Debug("dns_handler: write failed", "error", err)
		}
		return
	}

	q := req.Question[0]
	qname := q.Name
	qtype := q.Qtype

	// Opcode dispatch: RFC 2136 dynamic updates are handled by their own
	// module and never reach the query pipeline.
	if req.Opcode == dns.OpcodeUpdate {
		if h.server.updateHandler == nil {
			resp := new(dns.Msg)
			resp.SetRcode(req, dns.RcodeNotImplemented)
			_ = h.writeResponse(w, req, resp)
			return
		}
		// Zone-level update ACL.
		if h.server.zoneStore != nil && len(req.Question) > 0 &&
			!h.server.zoneStore.ACLAllows(zone.ACLUpdate, qname, clientIP) {
			slog.Warn("dns_handler: dynamic update denied by zone ACL", "zone", qname, "client", clientIP)
			resp := new(dns.Msg)
			resp.SetRcode(req, dns.RcodeRefused)
			_ = h.writeResponse(w, req, resp)
			return
		}
		// The listener verified the TSIG MAC against the raw wire bytes.
		// Re-packing the message inside the update handler loses the
		// original name compression and breaks the MAC, so pass the
		// authoritative result down. Fail closed whenever a TSIG RR is
		// present but no listener-side verification was possible.
		tsigStatus := w.TsigStatus()
		if req.IsTsig() != nil && !h.server.hasTSIGSecrets() {
			tsigStatus = errors.New("no TSIG keys configured on the listener")
		}
		resp, err := h.server.updateHandler.HandleUpdateFrom(req, clientIP, tsigStatus)
		if err != nil {
			slog.Error("dns_handler: dynamic update failed", "error", err)
			resp = new(dns.Msg)
			resp.SetRcode(req, dns.RcodeServerFailure)
		}
		_ = h.writeResponse(w, req, resp)
		return
	}

	// Inbound NOTIFY (RFC 1996): a primary announces a serial bump; trigger
	// a secondary refresh asynchronously and acknowledge with the local SOA.
	if req.Opcode == dns.OpcodeNotify {
		if h.server.notifyHandler != nil && len(req.Question) > 0 {
			// NOTIFY is unauthenticated by default: a flood of NOTIFYs (or a
			// spoofed source IP) would otherwise spawn one goroutine per
			// packet, each running a full AXFR plus a long write transaction.
			// Bound the concurrency and suppress repeats for the same zone
			// inside a short window.
			h.server.scheduleNotifyRefresh(qname)
		}
		resp := new(dns.Msg)
		resp.SetReply(req)
		resp.Authoritative = true
		if soa := h.server.zoneSOAFor(qname); soa != nil {
			resp.Answer = []dns.RR{soa}
		}
		_ = h.writeResponse(w, req, resp)
		return
	}

	// Zone transfer requests (AXFR/IXFR) are only meaningful over TCP.
	if qtype == dns.TypeAXFR || qtype == dns.TypeIXFR {
		h.serveZoneTransfer(w, req, qtype == dns.TypeIXFR, clientIP)
		return
	}

	// Query rate limiting (per client). Authoritative and recursive traffic
	// are both subject to it; disabled when no limiter is attached.
	if h.server.rateLimiter != nil && !h.server.rateLimiter.AllowQuery(normalizeClientIP(clientIP)) {
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeRefused)
		h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, "RATE_LIMITED", start, "", false, false)
		_ = h.writeResponse(w, req, resp)
		return
	}

	slog.Debug("dns_handler: received query",
		"client_ip", clientIP,
		"query_name", qname,
		"query_type", dns.TypeToString[qtype],
		"protocol", proto,
	)

	// RFC 4035 §3.2.1: RRSIGs are only sent when the client sets the EDNS DO
	// bit. The responder itself fails closed, so an unsigned or incomplete
	// zone never sees a signature here.
	dnssecOK := false
	if opt := req.IsEdns0(); opt != nil {
		dnssecOK = opt.Do()
	}

	// Step 1: Check local authoritative zones first.
	// Authoritative answers bypass recursion ACL checks. A zone-level query
	// ACL may refuse the client.
	resp, denied, found := h.server.lookupAuthoritative(qname, qtype, clientIP, dnssecOK)
	if denied {
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeRefused)
		AddEDE(resp, EDEFilteredPolicy, "query denied by zone ACL")
		h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, "REFUSED", start, "", false, false)
		_ = h.writeResponse(w, req, resp)
		return
	}
	if found {
		metrics.DNSAuthoritativeTotal.Inc()
		// SetReply resets Rcode to NOERROR; preserve the authoritative
		// negative-answer code (NXDOMAIN) computed by the zone lookup.
		rcode := resp.Rcode
		resp.SetReply(req)
		resp.Rcode = rcode
		h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, dns.RcodeToString[resp.Rcode], start, "", false, false)
		if err := h.writeResponse(w, req, resp); err != nil {
			slog.Debug("dns_handler: write failed", "error", err)
		}
		return
	}

	// Step 1b: RFC 6303 / RFC 6761 locally served zones. Queries inside
	// special-use namespaces never reach the internet. This runs after the
	// authoritative lookup so that an operator-hosted zone (e.g. example.com
	// or a .test lab zone) is served from the local zone data instead of being
	// shadowed by the reserved-namespace behaviour.
	if h.server.specialZonesEnabled() && isLocallyServed(qname) {
		resp := answerLocallyServed(req)
		h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, dns.RcodeToString[resp.Rcode], start, "", false, false)
		if err := h.writeResponse(w, req, resp); err != nil {
			slog.Debug("dns_handler: write failed", "error", err)
		}
		return
	}

	// Step 2: Check recursion ACL for non-authoritative queries.
	clientIPNet := net.ParseIP(clientIP)
	if clientIPNet == nil {
		clientIPNet = net.ParseIP("0.0.0.0")
	}

	if !h.server.isRecursionAllowed(clientIPNet) {
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeRefused)
		AddEDE(resp, EDEFilteredPolicy, "recursion denied by policy")
		h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, "REFUSED", start, "", false, false)
		if err := h.writeResponse(w, req, resp); err != nil {
			slog.Debug("dns_handler: write failed", "error", err)
		}
		return
	}

	// RD=0 means the client does not want recursion, so this server must not
	// send an upstream query on its behalf. Answering from the authoritative
	// data already happened above; a name this server is not authoritative for
	// is answered from the cache when possible and refused otherwise.
	//
	// Forwarding anyway would leak every internal name to the upstream, and it
	// would answer a question the client did not ask -- the probe a resolver
	// uses to learn whether a server is recursive.
	if !req.RecursionDesired {
		if cached := h.server.answerFromCacheOnly(req); cached != nil {
			h.writeQueryLog(clientIP, clientPort, proto, qname, qtype,
				dns.RcodeToString[cached.Rcode], start, "", true, false)
			if err := h.writeResponse(w, req, cached); err != nil {
				slog.Debug("dns_handler: write failed", "error", err)
			}
			return
		}
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeRefused)
		AddEDE(resp, EDEFilteredPolicy, "recursion not desired by the client")
		h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, "REFUSED", start, "", false, false)
		if err := h.writeResponse(w, req, resp); err != nil {
			slog.Debug("dns_handler: write failed", "error", err)
		}
		return
	}

	// Step 3: Match client policy.
	// (handled within filter.Check below)

	// Step 3b: Special policy zones (Technitium-style Allowed/Blocked zones).
	// Allowed zones bypass the blocking pipeline entirely; blocked zones
	// answer NXDOMAIN before any block list evaluation.
	special := ""
	if h.server.zoneStore != nil {
		special = h.server.zoneStore.MatchSpecial(qname)
	}

	// Step 4: Check allow list (whitelist).
	// Step 5: Check block list (security rules).
	var filterResult filter.CheckResult
	if special == "allowed" {
		filterResult.Blocked = false
	} else if special == "blocked" {
		filterResult.Blocked = true
		filterResult.ResponseType = "NXDOMAIN"
	} else {
		filterResult = h.server.filter.Check(qname, clientIP)
	}
	if filterResult.Blocked {
		resp := filter.GenerateBlockedResponse(req, filterResult.ResponseType, filterResult.ResponseData)
		if resp == nil {
			// DROP response type - don't respond at all.
			metrics.DNSDroppedTotal.Inc()
			h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, "DROP", start, "", false, true)
			return
		}
		if filterResult.ResponseType == "NXDOMAIN" {
			AddEDE(resp, EDEBlocked, "domain blocked by local policy")
		} else {
			AddEDE(resp, EDECensored, "domain blocked by local policy")
		}
		h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, filterResult.ResponseType, start, "", false, true)
		if err := h.writeResponse(w, req, resp); err != nil {
			slog.Debug("dns_handler: write failed", "error", err)
		}
		return
	}

	// Step 6: Check cache.
	// The cache is bypassed entirely for correctness when:
	//   - ECS data is forwarded upstream (passthrough/add mode): the cached
	//     answer would be tied to one client's topology; or
	//   - the client sets the DNSSEC OK (DO) bit: cached entries do not
	//     carry RRSIGs, so serving them would silently break DNSSEC-aware
	//     clients. Full chain-of-trust validation is planned for a later
	//     release (see Technitium parity notes).
	if h.server.cache != nil && !h.server.ecsCacheBypass() && !reqHasDO(req) {
		cachedMsg, hit, _ := h.server.cache.Get(qname, qtype)
		if hit {
			// Query blocking has already run before the cache lookup. Apply the
			// response-only checks here as well so a cached answer cannot bypass
			// rebinding or CNAME cloaking protection.
			if blockReason := h.responseBlockReason(cachedMsg, clientIP); blockReason != "" {
				blockedResp := filter.GenerateBlockedResponse(req, "NXDOMAIN", "")
				h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, blockReason, start, "", true, true)
				if err := h.writeResponse(w, req, blockedResp); err != nil {
					slog.Debug("dns_handler: write failed", "error", err)
				}
				return
			}

			// SetReply forces Rcode to NOERROR, which would silently turn a
			// cached NXDOMAIN/SERVFAIL into a success answer.
			rcode := cachedMsg.Rcode
			cachedMsg.SetReply(req)
			cachedMsg.Rcode = rcode
			h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, dns.RcodeToString[cachedMsg.Rcode], start, "", true, false)
			if err := h.writeResponse(w, req, cachedMsg); err != nil {
				slog.Debug("dns_handler: write failed", "error", err)
			}
			return
		}
	}

	// Step 7: Forward to upstream or recursive resolve.
	metrics.DNSRecursiveTotal.Inc()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	preparedReq := h.server.PrepareUpstreamMsg(req, clientIPNet)
	resp, fwd, duration, err := h.server.resolveSharedForward(ctx, preparedReq)
	if errors.Is(err, ErrInflightLimitReached) {
		// The shared table is deliberately bounded. Preserve availability under a
		// high-cardinality miss flood by using the existing per-request timeout
		// rather than allocating unbounded shared work.
		resp, fwd, duration, err = h.server.resolveForward(ctx, preparedReq)
	}
	if err != nil {
		slog.Error("dns_handler: forward failed",
			"query_name", qname,
			"error", err,
		)
		errResp := new(dns.Msg)
		errResp.SetRcode(req, dns.RcodeServerFailure)
		AddEDE(errResp, EDENoReachableAuthority, "all upstream forwarders failed")
		h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, "SERVFAIL", start, "", false, false)
		if err := h.writeResponse(w, req, errResp); err != nil {
			slog.Debug("dns_handler: write failed", "error", err)
		}
		return
	}

	// Step 7b: DNSSEC verdict on the forwarded answer, before it can be cached
	// or returned. A bogus answer must not reach the client as if it were good,
	// and an unvalidated one must not carry AD.
	if serve, rcode := h.server.validateUpstream(req, resp); !serve {
		bogus := new(dns.Msg)
		bogus.SetRcode(req, rcode)
		AddEDE(bogus, EDEDNSSECBogus, "upstream answer failed DNSSEC validation")
		h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, "SERVFAIL", start, "", false, true)
		if err := h.writeResponse(w, req, bogus); err != nil {
			slog.Debug("dns_handler: write failed", "error", err)
		}
		return
	}

	// Steps 8-9: apply response-only protections before caching or returning
	// an upstream response.
	if blockReason := h.responseBlockReason(resp, clientIP); blockReason != "" {
		blockedResp := filter.GenerateBlockedResponse(req, "NXDOMAIN", "")
		h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, blockReason, start, "", false, true)
		if err := h.writeResponse(w, req, blockedResp); err != nil {
			slog.Debug("dns_handler: write failed", "error", err)
		}
		return
	}

	// Step 10: Cache the response. DO-bit responses are not cached: the
	// entry would mix signed/unsigned answer variants for later lookups.
	// CD-bit responses are not cached either, and for a harder reason: CD=1
	// means validation failed, so the answer in resp may be bogus. A cache hit
	// is served without being validated again, so caching it would hand that
	// bogus data to every later CD=0 client -- one CD=1 query would poison the
	// cache for everyone.
	if h.server.cache != nil && !h.server.ecsCacheBypass() && !reqHasDO(req) && !req.CheckingDisabled {
		h.server.cache.Set(qname, qtype, resp)
	}

	// A shared upstream result retains the leader's transaction ID. Every
	// waiter receives a private response copy, so restore its own request ID
	// and question immediately before delivery.
	resp.Id = req.Id
	resp.Question = append([]dns.Question(nil), req.Question...)

	// Step 11: Generate response.
	upstream := ""
	if fwd != nil {
		upstream = fwd.Address
	}

	rcode := dns.RcodeToString[resp.Rcode]
	h.writeQueryLog(clientIP, clientPort, proto, qname, qtype, rcode, start, upstream, false, false)

	// Step 12: Write response through the transport-aware exit. This performs
	// real UDP RRset truncation before serialization rather than merely setting
	// TC on an oversized packet that would still violate the client buffer.
	if err := h.writeResponse(w, req, resp); err != nil {
		slog.Debug("dns_handler: write failed", "error", err)
	}

	_ = duration // Duration already logged via query log.
}

// writeResponse is the sole DNS response exit for normal requests. UDP is
// bounded to the request's EDNS advertised payload size (or 512 without EDNS)
// and uses miekg/dns's RR-aware Truncate implementation to set TC and remove
// overflow records safely. DoQ uses its own ResponseWriter network name and is
// intentionally never treated as conventional UDP.
func (h *DNSHandler) writeResponse(w dns.ResponseWriter, req, resp *dns.Msg) error {
	if resp == nil {
		return nil
	}
	if w.RemoteAddr().Network() == "udp" {
		limit := dns.MinMsgSize
		if opt := req.IsEdns0(); opt != nil && opt.UDPSize() >= dns.MinMsgSize {
			limit = int(opt.UDPSize())
		}
		if resp.Len() > limit {
			resp.Truncate(limit)
			// Truncate may leave Compress false if the uncompressed response fit.
			// Retain compression for normal DNS response efficiency.
			resp.Compress = true
		}
	}
	return w.WriteMsg(resp)
}

// qnameOf returns the first question name for logging, or "" when absent.
func qnameOf(m *dns.Msg) string {
	if m == nil || len(m.Question) == 0 {
		return ""
	}
	return m.Question[0].Name
}

// responseBlockReason runs the response-only policy checks shared by cache
// hits, upstream responses, and cache prefetches. Query blocking remains in
// the handler before cache lookup.
func (h *DNSHandler) responseBlockReason(resp *dns.Msg, clientIP string) string {
	return responseBlockReason(h.server.filter, resp, clientIP)
}

func responseBlockReason(engine *filter.FilterEngine, resp *dns.Msg, clientIP string) string {
	if engine.CheckRebindingProtection(resp, clientIP) {
		return "REBINDING"
	}
	if blockingEnabled, _ := engine.BlockingStatus(); blockingEnabled &&
		engine.CheckCNAMECloaking(resp) {
		return "CNAME_CLOAKING"
	}
	return ""
}

// reqHasDO reports whether the request carries the EDNS DNSSEC OK (DO) bit
// (RFC 4035 §4.3). DO-bit clients expect RRSIGs, which cached entries do
// not preserve.
func reqHasDO(req *dns.Msg) bool {
	if opt := req.IsEdns0(); opt != nil {
		return opt.Do()
	}
	return false
}

// extractClientAddr extracts the client IP and port from the DNS response writer.
func extractClientAddr(w dns.ResponseWriter) (string, int) {
	addr := w.RemoteAddr()
	host, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String(), 0
	}
	return host, mustAtoi(port)
}

// writeQueryLog asynchronously writes a query log entry.
func (h *DNSHandler) writeQueryLog(
	clientIP string, clientPort int, protocol string,
	qname string, qtype uint16, rcode string,
	start time.Time, upstream string, cached bool, blocked bool,
) {
	// Feed the in-memory Top-N statistics (dashboard) regardless of whether
	// persistent query logging is enabled. Cheap enough for the hot path.
	metrics.TopStatsGlobal.RecordWithRcode(clientIP, qname, blocked, rcode)

	// Feed Prometheus lifecycle counters (A1 parity with Technitium v15.0
	// metrics endpoint).
	metrics.RecordDNSQuery(
		dns.TypeToString[qtype], rcode,
		time.Since(start).Seconds(),
		cached, blocked,
	)

	if h.server.queryLog == nil {
		return
	}

	responseTime := float64(time.Since(start).Microseconds()) / 1000.0 // ms

	h.server.queryLog.Log(dnsquerylog.QueryLogEntry{
		ClientIP:       clientIP,
		ClientPort:     clientPort,
		Protocol:       strings.ToUpper(protocol),
		QueryName:      qname,
		QueryType:      dns.TypeToString[qtype],
		ResponseCode:   rcode,
		ResponseTimeMs: responseTime,
		Upstream:       upstream,
		Cached:         cached,
		Blocked:        blocked,
	})
}

// mustAtoi converts a string to an int. On any parse error the function
// returns 0 and records a warning. The previous implementation silently
// truncated the value at the first non-digit character, which is not what
// a numeric port is allowed to contain.
func mustAtoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		slog.Warn("dns_handler: parsing numeric value", "value", s, "error", err)
		return 0
	}
	return n
}

// serveZoneTransfer answers inbound AXFR/IXFR requests. Transfers are only
// served over TCP (RFC 5936 §4.2), require the transfer ACL to match the
// client address, and use TSIG when the request carries a signed query.
func (h *DNSHandler) serveZoneTransfer(w dns.ResponseWriter, req *dns.Msg, ixfr bool, clientIP string) {
	slog.Debug("dns_handler: zone transfer request", "zone", qnameOf(req), "ixfr", ixfr,
		"client", clientIP, "network", w.RemoteAddr().Network(),
		"tsig", req.IsTsig() != nil, "tsig_status", w.TsigStatus())
	if proto := w.RemoteAddr().Network(); proto != "tcp" {
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeRefused)
		_ = h.writeResponse(w, req, resp)
		return
	}

	if h.server.axfrHandler == nil || len(req.Question) == 0 {
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeRefused)
		_ = h.writeResponse(w, req, resp)
		return
	}

	zoneName := req.Question[0].Name

	// Zone-level transfer ACL; deny by default when a list is configured.
	if h.server.zoneStore != nil && !h.server.zoneStore.ACLAllows(zone.ACLTransfer, zoneName, clientIP) {
		slog.Warn("dns_handler: zone transfer denied by zone ACL", "zone", zoneName, "client", clientIP)
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeRefused)
		_ = h.writeResponse(w, req, resp)
		return
	}

	// ACL check by client address; deny by default.
	if !h.server.axfrHandler.CheckTransferACL(zoneName, clientIP) {
		slog.Warn("dns_handler: zone transfer denied by ACL", "zone", zoneName, "client", clientIP)
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeRefused)
		_ = h.writeResponse(w, req, resp)
		return
	}

	// TSIG: verify the signature itself. miekg/dns validates the MAC against
	// the raw request bytes and exposes the outcome via w.TsigStatus(); the
	// key name in the request is attacker-controlled and proves nothing.
	tsigKeyName := ""
	if req.IsTsig() != nil {
		if err := w.TsigStatus(); err != nil {
			slog.Warn("dns_handler: zone transfer rejected, TSIG verification failed",
				"zone", zoneName, "client", clientIP, "error", err)
			resp := new(dns.Msg)
			resp.SetRcode(req, dns.RcodeRefused)
			_ = h.writeResponse(w, req, resp)
			return
		}
		tsigKeyName = dns.Fqdn(req.IsTsig().Hdr.Name)
	}

	var (
		rrs []dns.RR
		err error
	)
	if ixfr {
		var clientSerial uint32
		if len(req.Ns) > 0 {
			if soa, ok := req.Ns[0].(*dns.SOA); ok {
				clientSerial = soa.Serial
			}
		}
		rrs, err = h.server.axfrHandler.HandleIXFR(zoneName, clientSerial, tsigKeyName)
	} else {
		rrs, err = h.server.axfrHandler.HandleAXFR(zoneName, tsigKeyName)
	}

	if err != nil {
		slog.Warn("dns_handler: zone transfer failed", "zone", zoneName, "ixfr", ixfr, "error", err)
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeRefused)
		_ = h.writeResponse(w, req, resp)
		return
	}

	// Stream the transfer as multiple DNS messages, ~100 RRs each.
	const chunk = 100
	if len(rrs) == 0 {
		resp := new(dns.Msg)
		resp.SetRcode(req, dns.RcodeServerFailure)
		_ = h.writeResponse(w, req, resp)
		return
	}
	for start := 0; start < len(rrs); start += chunk {
		end := start + chunk
		if end > len(rrs) {
			end = len(rrs)
		}
		msg := new(dns.Msg)
		msg.SetReply(req)
		msg.Authoritative = true
		msg.Answer = rrs[start:end]
		// SetReply copies the request's OPT/TSIG extras. A response that
		// carries the request's TSIG RR verbatim would be signed over the
		// wrong MAC chain, so the request's TSIG is dropped and a fresh
		// placeholder is attached below (RFC 8945 §5.3.1).
		if req.IsTsig() != nil {
			extra := msg.Extra[:0]
			for _, rr := range msg.Extra {
				if _, isTSIG := rr.(*dns.TSIG); !isTSIG {
					extra = append(extra, rr)
				}
			}
			msg.Extra = extra
		}
		// A TSIG-signed request must get a TSIG-signed reply. miekg only signs a
		// message that already carries a TSIG RR, so attach the placeholder
		// here; after the first message the remaining AXFR/IXFR messages are
		// signed over the timers only, chained from the previous MAC (RFC 8945
		// §5.3.1). Without this a strict secondary rejects the transfer with
		// "no signature found".
		if tsig := req.IsTsig(); tsig != nil {
			msg.SetTsig(tsig.Hdr.Name, tsig.Algorithm, 300, time.Now().Unix())
		}
		if err := h.writeResponse(w, req, msg); err != nil {
			slog.Debug("dns_handler: transfer write failed", "error", err)
			return
		}
		if tsig := req.IsTsig(); tsig != nil {
			if tw, ok := w.(interface{ TsigTimersOnly(bool) }); ok {
				tw.TsigTimersOnly(true)
			}
		}
	}
}
