package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
	"github.com/jincaiw/GoDDI/internal/dhcp/option"
	"github.com/jincaiw/GoDDI/internal/dhcp/reservation"
	"github.com/jincaiw/GoDDI/internal/dhcp/scope"

	dhcpinternal "github.com/jincaiw/GoDDI/internal/dhcp"
)

// fqdnLabelRegex matches a single valid DNS label per RFC 1035 §2.3.4.
// Labels are 1-63 characters of letters, digits, and hyphens, not starting
// or ending with a hyphen.
var fqdnLabelRegex = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// maxFQDNLength is the maximum total length of a fully-qualified domain name
// (RFC 1035 §2.3.4 limits a domain name to 255 octets in DNS wire format).
const maxFQDNLength = 253

// validateFQDN returns the FQDN unchanged if it is well-formed, or an empty
// string if the FQDN should be rejected. See RFC 1035 §2.3.4 for label
// length and character rules.
func validateFQDN(fqdn string) string {
	if fqdn == "" || len(fqdn) > maxFQDNLength {
		return ""
	}
	// Strip optional trailing dot.
	fqdn = trimTrailingDot(fqdn)
	if fqdn == "" {
		return ""
	}
	labels := splitLabels(fqdn)
	if len(labels) == 0 {
		return ""
	}
	for _, l := range labels {
		if !fqdnLabelRegex.MatchString(l) {
			return ""
		}
	}
	return fqdn
}

func trimTrailingDot(s string) string {
	if len(s) > 0 && s[len(s)-1] == '.' {
		return s[:len(s)-1]
	}
	return s
}

func splitLabels(fqdn string) []string {
	var labels []string
	start := 0
	for i := 0; i < len(fqdn); i++ {
		if fqdn[i] == '.' {
			labels = append(labels, fqdn[start:i])
			start = i + 1
		}
	}
	labels = append(labels, fqdn[start:])
	return labels
}

// extractHostname returns a validated hostname, preferring Option 81 (Client
// FQDN) over the HostName option. Empty string if neither produces a valid
// hostname.
func extractHostname(msg *dhcpv4.DHCPv4) string {
	if fqdnOpt := msg.Options.Get(dhcpv4.OptionFQDN); fqdnOpt != nil {
		if fqdn := dhcpinternal.HandleClientFQDN(fqdnOpt); fqdn != "" {
			if v := validateFQDN(fqdn); v != "" {
				return v
			}
		}
	}
	return validateFQDN(msg.HostName())
}

// HandleDiscover handles a DHCP DISCOVER message.
// Processing flow:
//  1. Find matching scope by relay agent IP, client address or receiving interface
//  2. Check for existing reservation (MAC match)
//  3. If no reservation, reserve an available address as an OFFER
//  4. Build response with scope options + reservation options
//  5. Log DHCP event
//
// The address is recorded with status 'offered', not 'active': no binding
// exists until the client confirms it with a REQUEST (RFC 2131 §4.3.1).
// Writing an active lease here would let a client that never sends REQUEST —
// or a scanner walking the range — hold addresses for the full lease time and
// exhaust the scope.
//
// DNS is not touched from DISCOVER for the same reason: the name must follow
// the confirmed binding, not a proposal.
// findScopedReservation resolves a client identity *inside the selected
// scope*. A MAC alone is not an identity: the same hardware may be legitimate
// in two scopes, and a DHCP client-id option can distinguish two clients that
// happen to share a MAC. The global-UNIQUE legacy column may only be used as a
// compatibility fallback when its row belongs to this scope.
func (s *Server) findScopedReservation(sc *scope.Scope, msg *dhcpv4.DHCPv4, mac string) (*reservation.Reservation, error) {
	if sc == nil || s.reservMgr == nil {
		return nil, nil
	}
	ident, err := reservation.NewIdentity(reservation.IdentityMAC, mac)
	if err != nil {
		return nil, err
	}
	if raw := msg.Options.Get(dhcpv4.OptionClientIdentifier); len(raw) > 0 {
		if len(raw) > 0 {
			ident, err = reservation.NewIdentity(reservation.IdentityClientID,
				hex.EncodeToString(raw))
			if err != nil {
				return nil, err
			}
		}
	}
	found, err := s.reservMgr.GetScopedReservation(sc.ID, ident)
	if err != nil || found != nil {
		return found, err
	}
	if ident.Type == reservation.IdentityMAC {
		return s.reservMgr.GetLegacyReservationByScopeMAC(sc.ID, mac)
	}
	return nil, nil
}

func (s *Server) HandleDiscover(msg *dhcpv4.DHCPv4, ifaceName string, serverIP net.IP) (*dhcpv4.DHCPv4, error) {
	mac := msg.ClientHWAddr.String()
	hostname := extractHostname(msg)

	// Step 1: Find matching scope.
	sc, err := s.findScope(msg, ifaceName)
	if err != nil {
		return nil, fmt.Errorf("no matching scope: %w", err)
	}

	// Step 2: Check for existing reservation.
	var targetIP string
	var reservID string
	reserv, err := s.findScopedReservation(sc, msg, mac)
	if err == nil && reserv != nil && reserv.Enabled {
		targetIP = reserv.IPAddress
		reservID = reserv.ID
		slog.Debug("DHCP: found reservation for DISCOVER", "mac", mac, "ip", targetIP)
	}

	// A client that already holds an in-pool binding in this scope keeps it
	// across a new DISCOVER. Reservations above are authoritative: an operator
	// assigning a different address must win over affinity.
	if reservID == "" {
		if own, ownErr := s.leaseMgr.GetLeaseByMAC(mac); ownErr == nil && own != nil &&
			own.ScopeID == sc.ID && ipInRange(net.ParseIP(own.IPAddress), net.ParseIP(sc.StartIP), net.ParseIP(sc.EndIP)) {
			targetIP = own.IPAddress
			slog.Debug("DHCP: reusing live lease for DISCOVER", "mac", mac, "ip", targetIP)
		}
	}

	// Step 3: Reserve an address, or refresh the reservation. The transaction
	// is recorded on the hold so a later REQUEST naming another server can
	// withdraw exactly this offer.
	xid := msg.TransactionID.String()
	var offer *lease.Lease
	if targetIP != "" {
		offer, err = s.reserveForTransaction(sc.ID, targetIP, mac, hostname, xid)
		if err != nil && !errors.Is(err, lease.ErrAddressTaken) {
			return nil, fmt.Errorf("failed to reserve reserved IP %s: %w", targetIP, err)
		}
		if errors.Is(err, lease.ErrAddressTaken) {
			// The address is administratively reserved to this MAC but held by
			// someone else: that is a real conflict an operator must resolve,
			// not something to paper over by offering a different address.
			return nil, fmt.Errorf("reserved IP %s is held by another client", targetIP)
		}
	} else {
		offer, err = s.reserveAddressForXID(sc, mac, hostname, xid)
		if err != nil {
			return nil, err
		}
		targetIP = offer.IPAddress
		slog.Debug("DHCP: reserved address for DISCOVER", "mac", mac, "ip", targetIP)
	}

	// Tell the second copy an address is now spoken for, without waiting for it.
	// An offer is not a promise -- it expires, and a client that never sees it
	// has lost a round trip rather than an address -- so it does not belong on
	// the path that decides whether a client gets an answer. It is replicated
	// all the same, because a mirror that has never heard of the offer would
	// hand the same address to the next client after a takeover.
	s.replicateLeaseState(offer)

	// Step 4: Build response with options.
	leaseDuration := time.Duration(sc.LeaseTime) * time.Second
	if leaseDuration == 0 {
		leaseDuration = 86400 * time.Second
	}

	// Build option map from database.
	optionMap, err := s.optionMgr.BuildOptionMapForScope(sc.ID, reservID)
	if err != nil {
		slog.Warn("DHCP: failed to build option map", "error", err)
		optionMap = make(map[int]string)
	}

	// Add scope-level defaults if not already in option map.
	if _, ok := optionMap[option.OptionSubnetMask]; !ok && sc.SubnetMask != "" {
		optionMap[option.OptionSubnetMask] = sc.SubnetMask
	}
	if _, ok := optionMap[option.OptionRouter]; !ok && sc.Router != "" {
		optionMap[option.OptionRouter] = sc.Router
	}
	if _, ok := optionMap[option.OptionDNSServers]; !ok && sc.DNSServers != "" {
		optionMap[option.OptionDNSServers] = sc.DNSServers
	}
	if _, ok := optionMap[option.OptionDomainName]; !ok && sc.DomainName != "" {
		optionMap[option.OptionDomainName] = sc.DomainName
	}
	if _, ok := optionMap[option.OptionLeaseTime]; !ok {
		optionMap[option.OptionLeaseTime] = fmt.Sprintf("%d", sc.LeaseTime)
	}
	if _, ok := optionMap[option.OptionNTPServers]; !ok && sc.NTPServers != "" {
		optionMap[option.OptionNTPServers] = sc.NTPServers
	}

	// Get requested options from Parameter Request List.
	var requestedOptions []dhcpv4.OptionCode
	if prl := msg.ParameterRequestList(); prl != nil {
		requestedOptions = prl
	}

	// Build DHCP options.
	dhcpOptions := option.BuildOptions(sc.ID, reservID, requestedOptions, optionMap)

	// Build OFFER response.
	parsedIP := net.ParseIP(targetIP)
	if parsedIP == nil {
		return nil, fmt.Errorf("invalid IP: %s", targetIP)
	}

	resp, err := dhcpv4.NewReplyFromRequest(msg,
		dhcpv4.WithMessageType(dhcpv4.MessageTypeOffer),
		dhcpv4.WithServerIP(serverIP),
		dhcpv4.WithYourIP(parsedIP),
		dhcpv4.WithLeaseTime(uint32(leaseDuration.Seconds())),
	)
	if err != nil {
		return nil, fmt.Errorf("building OFFER: %w", err)
	}

	// Apply options.
	for _, opt := range dhcpOptions {
		resp.Options.Update(opt)
	}

	// RFC 2131 §4.3.1 requires the Server Identifier (option 54) in DHCPOFFER
	// and DHCPACK. WithServerIP only sets siaddr (the next-server field).
	applyServerIdentifier(resp, serverIP)

	// Step 5: Log event.
	if s.eventLogger != nil {
		_ = s.eventLogger.LogDHCPEvent(dhcpinternal.EventOffer, sc.ID, mac, targetIP, "OFFER sent")
	}

	return resp, nil
}

// reserveAddress picks a free address in the scope and reserves it for a
// DISCOVER, retrying a bounded number of times.
//
// FindAvailableIP is a read and the reservation is a separate write, so two
// concurrent DISCOVERs can select the same candidate; the unique index on
// (scope_id, ip_address) rejects the loser, which retries with the next free
// address instead of failing the client outright.
// reserveAddress picks a free address in the scope and writes the offer.
//
// It returns the row it wrote rather than just the address. The row is what
// the second copy needs, and looking it up again afterwards would be a second
// query racing the first client to send its REQUEST.
func (s *Server) reserveAddress(sc *scope.Scope, mac, hostname string) (*lease.Lease, error) {
	return s.reserveAddressForXID(sc, mac, hostname, "")
}

// reserveAddressForXID records which transaction an offer hold answers, so a
// client that later selects a different server can withdraw exactly that hold.
func (s *Server) reserveAddressForXID(sc *scope.Scope, mac, hostname, xid string) (*lease.Lease, error) {
	const attempts = 5

	var lastErr error
	for i := 0; i < attempts; i++ {
		ip, err := s.leaseMgr.FindAvailableIP(sc.ID)
		if err != nil {
			return nil, err
		}

		// Conflict probe before the reservation is written. The three outcomes
		// are deliberately different:
		//   - in use: quarantine the address and try the next candidate;
		//   - free: nothing answered, so allocate;
		//   - failed: the probe could not run (no raw socket). It is handled
		//     below by falling through to the reservation rather than skipping,
		//     because skipping every candidate is a total allocation outage and
		//     inconclusive is not evidence of a conflict. An operator who needs
		//     strictness can leave the check off and rely on the lease table,
		//     which is exact.
		if sc.PingCheckEnabled {
			switch lease.ProbeAddress(ip) {
			case lease.ProbeInUse:
				slog.Warn("DHCP: IP conflict detected", "ip", ip, "scope", sc.ID)
				if s.eventLogger != nil {
					_ = s.eventLogger.LogDHCPEvent(dhcpinternal.EventConflict, sc.ID, mac, ip, "IP already in use")
				}
				quarantined, err := s.leaseMgr.QuarantineIP(sc.ID, ip, mac)
				if err != nil {
					slog.Error("DHCP: failed to quarantine conflicting IP", "ip", ip, "error", err)
				}
				s.replicateLeaseState(quarantined)
				continue
			case lease.ProbeFailed:
				// Inconclusive is not evidence of a conflict. Skipping here
				// burned every candidate the caller tries, so a scope with the
				// ping check enabled could not allocate at all -- an outage
				// behind a knob whose purpose is a safety check. An inconclusive
				// probe therefore falls through to the reservation, which is the
				// same protection every scope without the check has.
				slog.Debug("DHCP: conflict probe inconclusive; proceeding with the reservation",
					"ip", ip, "scope", sc.ID)
			}
		}

		offer, err := s.reserveForTransaction(sc.ID, ip, mac, hostname, xid)
		if err != nil {
			lastErr = err
			continue // lost the race for this address; try the next candidate
		}
		return offer, nil
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("every candidate address in scope %s conflicted", sc.ID)
	}
	return nil, fmt.Errorf("could not reserve an address after %d attempts: %w", attempts, lastErr)
}

// requestState classifies a DHCPREQUEST per RFC 2131 §4.3.2. The three states
// demand different server behaviour (ACK / NAK / silence), which the previous
// implementation collapsed into a single "honour the requested address" path.
type requestState int

const (
	// requestSelecting: the client accepts an OFFER from this server, so the
	// message carries our server identifier plus the requested address.
	requestSelecting requestState = iota
	// requestInitReboot: the client revalidates an address it was assigned
	// earlier. No server identifier and no ciaddr, but a requested address.
	requestInitReboot
	// requestRenewing: the client extends an existing binding. No server
	// identifier; ciaddr holds the address already in use.
	requestRenewing
)

// classifyRequest decides how a DHCPREQUEST must be handled and which address it
// concerns. ok is false when the message must be ignored entirely.
func (s *Server) classifyRequest(msg *dhcpv4.DHCPv4) (requestState, net.IP, bool) {
	// RFC 2131 §4.3.2 fixes which fields each state carries, and the table is
	// not a suggestion:
	//
	//              server-id   requested-ip   ciaddr
	//   SELECTING  MUST        MUST           MUST NOT
	//   INIT-REBOOT MUST NOT   MUST           MUST NOT
	//   RENEWING   MUST NOT    MUST NOT       MUST
	//   REBINDING  MUST NOT    MUST NOT       MUST
	//
	// A message that mixes them cannot be mapped to a state, so there is no
	// correct answer to give it. A NAK would tell a client to discard a binding
	// that may be perfectly valid; an ACK would promise an address on the
	// strength of a message that contradicts itself. Silence lets the client
	// retry with a well-formed message.
	sid := msg.ServerIdentifier()
	hasSID := sid != nil && !sid.IsUnspecified()
	reqIP := msg.RequestedIPAddress()
	hasReqIP := reqIP != nil && !reqIP.IsUnspecified()
	hasCIAddr := msg.ClientIPAddr != nil && !msg.ClientIPAddr.IsUnspecified()

	if hasSID && hasCIAddr {
		// SELECTING forbids ciaddr. A client that both names a server and
		// already holds an address is not in any state this server can serve.
		slog.Warn("DHCP: REQUEST carries a server identifier and ciaddr; no state matches",
			"mac", msg.ClientHWAddr.String())
		return requestSelecting, nil, false
	}
	if !hasSID && hasCIAddr && hasReqIP {
		// RENEWING/REBINDING forbid option 50: the address is named by ciaddr.
		slog.Warn("DHCP: REQUEST carries ciaddr and a requested address; no state matches",
			"mac", msg.ClientHWAddr.String())
		return requestRenewing, nil, false
	}

	if hasSID {
		if !s.isOurServerID(sid) {
			// The client chose a different server; answering would violate
			// RFC 2131 §4.3.2 and can leave two servers fighting over one
			// client, each NAKing the other's ACK.
			//
			// Staying silent is not the whole obligation: the OFFER this
			// server made for *this* transaction was never committed, so it
			// must be withdrawn or the address stays reserved until the hold
			// expires for a client that chose somebody else. Withdrawing only
			// the matching transaction leaves a concurrent OFFER and any
			// binding the client already holds untouched.
			s.withdrawOwnOffer(msg)
			return requestSelecting, nil, false
		}
		if !hasReqIP {
			return requestSelecting, nil, false
		}
		return requestSelecting, reqIP, true
	}

	if hasCIAddr {
		return requestRenewing, msg.ClientIPAddr, true
	}

	if hasReqIP {
		return requestInitReboot, reqIP, true
	}

	return requestInitReboot, nil, false
}

// isOurServerID reports whether a DHCP server identifier belongs to this host.
func (s *Server) isOurServerID(ip net.IP) bool {
	for _, own := range s.serverIPs {
		if own != nil && own.Equal(ip) {
			return true
		}
	}
	return false
}

// HandleRequest handles a DHCP REQUEST message.
//
// The three states defined by RFC 2131 §4.3.2 are handled separately:
//
//   - SELECTING  — the client accepts our OFFER: the address must be free or
//     already held for this client, otherwise NAK.
//   - INIT-REBOOT — the client revalidates an earlier assignment: ACK when our
//     binding matches, NAK when it disagrees, and stay silent when we have no
//     record of the client at all, so it can try another server instead of
//     being told its working address is invalid.
//   - RENEWING/REBINDING — the client extends a binding named by ciaddr.
//
// A REQUEST carrying another server's identifier is dropped without a reply.
func (s *Server) HandleRequest(msg *dhcpv4.DHCPv4, ifaceName string, serverIP net.IP) (*dhcpv4.DHCPv4, error) {
	mac := msg.ClientHWAddr.String()

	state, requestedIP, ok := s.classifyRequest(msg)
	if !ok {
		slog.Debug("DHCP: REQUEST not addressed to this server, ignoring",
			"mac", mac, "state", state)
		return nil, nil
	}

	requestedIP4 := requestedIP.To4()
	if requestedIP4 == nil {
		// IPv6 in a DHCPv4 message is malformed; dropping is safer than NAKing
		// a packet we cannot interpret.
		slog.Debug("DHCP: REQUEST with a non-IPv4 address, ignoring", "mac", mac, "ip", requestedIP)
		return nil, nil
	}
	requestedIP = requestedIP4

	// Find matching scope by giaddr, ciaddr, requested address or interface.
	sc, err := s.findScope(msg, ifaceName)
	if err != nil {
		// We are not authoritative for this address. Silence is the only safe
		// answer: a NAK would tell the client to discard a binding that may be
		// perfectly valid on the subnet it actually belongs to.
		slog.Debug("DHCP: no scope for REQUEST, ignoring",
			"mac", mac, "ip", requestedIP, "state", state)
		return nil, nil
	}

	// Check for reservation.
	var reservID string
	reserv, err := s.findScopedReservation(sc, msg, mac)
	if err == nil && reserv != nil && reserv.Enabled {
		reservID = reserv.ID
		// If reservation IP doesn't match requested IP, NAK.
		if reserv.IPAddress != requestedIP.String() {
			return s.buildNAKWithMsg(msg, serverIP,
				fmt.Sprintf("requested IP %s does not match reservation %s", requestedIP, reserv.IPAddress)), nil
		}
	}

	// The address must be inside this scope's pool. A renewal of an address
	// inside the subnet but outside the pool (a statically configured host) is
	// allowed: the pool bounds govern allocation, not the confirmation of a
	// binding the client already has.
	if state != requestRenewing {
		startIP := net.ParseIP(sc.StartIP)
		endIP := net.ParseIP(sc.EndIP)
		if startIP == nil || endIP == nil {
			return nil, fmt.Errorf("invalid scope IP range")
		}
		if !ipInRange(requestedIP, startIP, endIP) {
			return s.buildNAKWithMsg(msg, serverIP,
				fmt.Sprintf("requested IP %s not in scope range", requestedIP)), nil
		}
	}

	// Never bind an infrastructure address. The pool check above normally
	// excludes the server's and gateway's own addresses, but the RENEWING path
	// deliberately skips the pool bounds so a statically configured host can
	// renew an in-subnet address. That allowance must not let any client claim
	// the DHCP server's own address or the scope's gateway: those are never a
	// client binding, and recording one would shadow the infrastructure itself.
	if infra, why := s.isInfrastructureAddress(sc, requestedIP); infra {
		return s.buildNAKWithMsg(msg, serverIP, why), nil
	}

	// A quarantined address is refused before anything else looks at it. The
	// tombstone is not a held lease -- GetHeldLeaseByIP excludes conflict on
	// purpose -- so this needs its own lookup; without it the quarantine read as
	// "no lease" and a REQUEST committed straight over it.
	quarantined, err := s.leaseMgr.GetQuarantinedLeaseByIP(requestedIP.String())
	if err != nil {
		return nil, fmt.Errorf("failed to query quarantine for IP %s: %w", requestedIP, err)
	}
	if quarantined != nil {
		return s.buildNAKWithMsg(msg, serverIP,
			fmt.Sprintf("IP %s is quarantined after a conflict", requestedIP)), nil
	}

	// Look up whatever currently holds the address: a confirmed binding or an
	// outstanding reservation both make it unavailable to another client.
	held, err := s.leaseMgr.GetHeldLeaseByIP(requestedIP.String())
	if err != nil {
		return nil, fmt.Errorf("failed to query lease for IP %s: %w", requestedIP, err)
	}
	if held != nil && held.MACAddress != mac {
		return s.buildNAKWithMsg(msg, serverIP,
			fmt.Sprintf("IP %s is held by another client", requestedIP)), nil
	}

	// An address IPAM has fenced off is not a NEW client binding. The allocator
	// skips these when choosing a candidate, but a client that names the address
	// directly never goes through the allocator.
	//
	// The client's own live binding is exempt, and that exemption is the point:
	// the fenced statuses include reserved and static, which are exactly what an
	// operator sets when pinning a client to an address. NAKing the holder would
	// take a working address away from the client the operator pinned, so an
	// existing binding rides to its own expiry while a fresh claim is refused.
	if held == nil || !strings.EqualFold(held.MACAddress, mac) {
		if status, ferr := s.leaseMgr.FencedStatusOf(requestedIP.String()); ferr != nil {
			return nil, fmt.Errorf("failed to query the IPAM fence for IP %s: %w", requestedIP, ferr)
		} else if status != "" {
			return s.buildNAKWithMsg(msg, serverIP,
				fmt.Sprintf("IP %s is %s in IPAM and cannot be assigned", requestedIP, status)), nil
		}
	}

	// An address reserved for another client is not available, even though no
	// lease holds it yet. The reservation lookup above resolves only the
	// requester's own identity, so a reservation belonging to somebody else was
	// invisible by address: a REQUEST naming a reserved-but-never-leased address
	// found no held lease and the operator's reservation was handed out.
	if s.reservMgr != nil {
		reserved, err := s.reservMgr.GetReservationByIP(sc.ID, requestedIP.String())
		if err != nil {
			return nil, fmt.Errorf("failed to query reservation for IP %s: %w", requestedIP, err)
		}
		if reserved != nil && !strings.EqualFold(reserved.MACAddress, mac) {
			return s.buildNAKWithMsg(msg, serverIP,
				fmt.Sprintf("IP %s is reserved for another client", requestedIP)), nil
		}
	}

	// The pool bounds govern allocation, not the confirmation of a binding
	// the client already has, so a statically configured host may renew an
	// in-subnet/out-of-pool address. When the operator has chosen
	// "existing-binding-only" that allowance is withdrawn for addresses with
	// no held lease and no operator-created reservation: such a claim would
	// create a brand-new binding for an address the pool never allocated.
	// In-pool renewals are unaffected either way.
	if s.strictOutOfPoolRenewal() && state == requestRenewing && held == nil && reservID == "" {
		startIP := net.ParseIP(sc.StartIP)
		endIP := net.ParseIP(sc.EndIP)
		if startIP != nil && endIP != nil && !ipInRange(requestedIP, startIP, endIP) {
			return s.buildNAKWithMsg(msg, serverIP,
				fmt.Sprintf("renewing out-of-pool address %s requires an existing binding", requestedIP)), nil
		}
	}

	// INIT-REBOOT with nothing holding the address: either we never knew this
	// client (stay silent) or its binding points somewhere else (NAK so it
	// restarts discovery).
	if state == requestInitReboot && held == nil {
		own, err := s.leaseMgr.GetLeaseByMAC(mac)
		if err != nil {
			return nil, fmt.Errorf("failed to query lease for MAC %s: %w", mac, err)
		}
		if own == nil {
			slog.Debug("DHCP: INIT-REBOOT for an unknown client, staying silent",
				"mac", mac, "ip", requestedIP)
			return nil, nil
		}
		if own.IPAddress != requestedIP.String() {
			return s.buildNAKWithMsg(msg, serverIP,
				fmt.Sprintf("client %s is bound to %s, not %s", mac, own.IPAddress, requestedIP)), nil
		}
		// own.IPAddress == requestedIP would have been found by
		// GetHeldLeaseByIP, so this is unreachable; stay silent rather than
		// guess.
		return nil, nil
	}

	leaseDuration := time.Duration(sc.LeaseTime) * time.Second
	if leaseDuration == 0 {
		leaseDuration = 86400 * time.Second
	}

	// Any path that re-commits an address the client already holds confirms a
	// promise that was already made -- RENEW and REBIND directly, and a
	// SELECTING request for the address this client is already bound to. If an
	// operator has since shortened the scope's lease time, applying the new,
	// shorter value here takes time away from a binding the client was told it
	// had and that another client may already be held out of the address for.
	// Keep the longer of the configured duration and the commitment on disk:
	// re-committing may extend a promise, never shorten one.
	if held != nil && held.Status == lease.LeaseStatusActive && held.MACAddress == mac {
		if end, err := time.Parse("2006-01-02T15:04:05Z", held.LeaseEnd); err == nil {
			if remaining := time.Until(end); remaining > leaseDuration {
				leaseDuration = remaining
			}
		} else {
			// A stored expiry this process cannot parse is not a reason to
			// guess: keep the configured duration and make the failure visible.
			slog.Warn("DHCP: cannot read the existing lease expiry; renewal will use the configured duration",
				"lease", held.ID, "lease_end", held.LeaseEnd, "error", err)
		}
	}

	hostname := extractHostname(msg)

	// There is no second copy, and no operator has said this node may run
	// without one. Nothing below this line is done: not the write, not the
	// reply.
	//
	// Not writing is the deliberate part. A binding that was never promised to
	// anybody still occupies a row, and an address held by a client that was
	// never told about it is an address the pool cannot hand out. Staying
	// silent and staying clean are the same decision here, and the alternative
	// -- write, then discover the second copy is gone -- leaves a trail of
	// phantom leases for as long as the pair is broken.
	if s.leaseReplicator != nil && !s.leaseReplicator.MayBind() {
		slog.Warn("DHCP: withholding the ACK; this node has no second copy of the binding",
			"mac", mac, "ip", requestedIP, "state", "paused")
		return nil, nil
	}

	// D-09 (opt-in): refuse to commit a binding for a scope whose subnet has no
	// local IPAM projection. Silence, not NAK: the address may be fine, the
	// server just cannot confirm the config is current.
	if s.scopeProjectionGuard != nil {
		if err := s.scopeProjectionGuard(sc.ID, sc.Subnet); err != nil {
			slog.Warn("DHCP: withholding the ACK; scope IPAM projection missing",
				"scope", sc.ID, "subnet", sc.Subnet, "error", err)
			return nil, nil
		}
	}

	// Commit the binding BEFORE building the ACK: the client treats the ACK as
	// authoritative, so the state it relies on must already be durable.
	var bound *lease.Lease
	factsMutationCommitted := false
	observed := LeaseObservedBind
	factsCfg, spaceID, useFacts, err := s.resolveLeaseFactSpace(sc.ID, requestedIP.String())
	if err != nil {
		return nil, err
	}
	switch {
	case held == nil:
		if useFacts {
			bound, err = factsCfg.Caller.BindLease(context.Background(), "", factsCfg.Source, spaceID,
				sc.ID, requestedIP.String(), mac, hostname, leaseDuration)
			factsMutationCommitted = err == nil
		} else {
			bound, err = s.leaseMgr.CreateLease(sc.ID, requestedIP.String(), mac, hostname, leaseDuration)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to create lease: %w", err)
		}
	case held.Status == lease.LeaseStatusOffered:
		// Promote the reservation made by the matching DISCOVER.
		if useFacts {
			bound, err = factsCfg.Caller.ActivateLease(context.Background(), "", factsCfg.Source, spaceID, held.ID, leaseDuration)
			factsMutationCommitted = err == nil
		} else {
			bound, err = s.leaseMgr.ActivateLease(held.ID, leaseDuration)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to activate lease: %w", err)
		}
	default:
		if useFacts {
			bound, err = factsCfg.Caller.RenewLease(context.Background(), "", factsCfg.Source, spaceID, held.ID, leaseDuration)
			factsMutationCommitted = err == nil
		} else {
			bound, err = s.leaseMgr.RenewLease(held.ID, leaseDuration)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to renew lease: %w", err)
		}
		observed = LeaseObservedRenew
	}

	// The binding is durable here. Before the client is told it holds the
	// address, a second machine has to have it too, or a power loss on this one
	// becomes two clients using one address on the next boot.
	//
	// A failure to confirm is answered with silence, not with a NAK. A NAK says
	// "this address is not usable", and the client acts on that by abandoning
	// it and starting over; the truth is that this server cannot make a promise
	// right now, and the address is fine. Silence leaves the client retrying,
	// and the retry lands on the same address once the second copy is back.
	if s.leaseReplicator != nil {
		var confirmErr error
		if factsMutationCommitted {
			if sequenceReader, ok := factsCfg.Caller.(LeaseFactsSequenceReader); ok {
				factsSeq, err := sequenceReader.CurrentSequence(context.Background())
				if err != nil {
					confirmErr = fmt.Errorf("read committed DHCP facts sequence: %w", err)
				} else if factsReplicator, ok := s.leaseReplicator.(FactsAwareLeaseReplicator); ok {
					confirmErr = factsReplicator.ConfirmFacts(context.Background(), bound, factsSeq)
				} else {
					confirmErr = errors.New("DHCP facts mutation committed but HA replicator cannot confirm facts")
				}
			} else {
				confirmErr = errors.New("DHCP facts mutation committed without a sequence reader")
			}
		} else {
			confirmErr = s.leaseReplicator.Confirm(context.Background(), bound)
		}
		if confirmErr != nil {
			slog.Warn("DHCP: withholding the ACK; the second copy did not confirm",
				"mac", mac, "ip", requestedIP, "lease_id", bound.ID, "error", confirmErr)
			return nil, nil
		}
	}

	// The staged WAL path has its own durable boundary. Keep this gate after
	// the lease mutation and replication confirmation but before any ACK is
	// built, so a failed flush cannot be mistaken for a client-visible lease.
	if err := RequireDurable(context.Background(), s.durableGate, bound); err != nil {
		slog.Warn("DHCP: withholding the ACK; lease WAL durable boundary failed",
			"mac", mac, "ip", requestedIP, "lease_id", bound.ID, "error", err)
		return nil, nil
	}

	// Build option map.
	optionMap, err := s.optionMgr.BuildOptionMapForScope(sc.ID, reservID)
	if err != nil {
		slog.Warn("DHCP: failed to build option map", "error", err)
		optionMap = make(map[int]string)
	}

	// Add scope-level defaults.
	if _, ok := optionMap[option.OptionSubnetMask]; !ok && sc.SubnetMask != "" {
		optionMap[option.OptionSubnetMask] = sc.SubnetMask
	}
	if _, ok := optionMap[option.OptionRouter]; !ok && sc.Router != "" {
		optionMap[option.OptionRouter] = sc.Router
	}
	if _, ok := optionMap[option.OptionDNSServers]; !ok && sc.DNSServers != "" {
		optionMap[option.OptionDNSServers] = sc.DNSServers
	}
	if _, ok := optionMap[option.OptionDomainName]; !ok && sc.DomainName != "" {
		optionMap[option.OptionDomainName] = sc.DomainName
	}
	if _, ok := optionMap[option.OptionLeaseTime]; !ok {
		optionMap[option.OptionLeaseTime] = fmt.Sprintf("%d", int(leaseDuration.Seconds()))
	}

	// Get requested options.
	var requestedOptions []dhcpv4.OptionCode
	if prl := msg.ParameterRequestList(); prl != nil {
		requestedOptions = prl
	}

	dhcpOptions := option.BuildOptions(sc.ID, reservID, requestedOptions, optionMap)

	// Build ACK response.
	resp, err := dhcpv4.NewReplyFromRequest(msg,
		dhcpv4.WithMessageType(dhcpv4.MessageTypeAck),
		dhcpv4.WithServerIP(serverIP),
		dhcpv4.WithYourIP(requestedIP),
		dhcpv4.WithLeaseTime(uint32(leaseDuration.Seconds())),
	)
	if err != nil {
		return nil, fmt.Errorf("building ACK: %w", err)
	}

	for _, opt := range dhcpOptions {
		resp.Options.Update(opt)
	}

	// RFC 2131 §4.3.1 requires the Server Identifier (option 54) in DHCPOFFER
	// and DHCPACK. WithServerIP only sets siaddr (the next-server field).
	applyServerIdentifier(resp, serverIP)

	// The commitment is durable here, before the datagram is written. Record
	// the attempt so a crash or a blocked socket cannot leave a promise the
	// server has no record of making. A recorder that refuses means the ACK
	// must not go out at all: an unrecorded promise is not a promise.
	ackDeadline, err := s.recordAckAttempt(bound, leaseDuration)
	if err != nil {
		slog.Warn("DHCP: withholding the ACK; the attempt could not be recorded",
			"mac", mac, "ip", requestedIP, "lease_id", bound.ID, "error", err)
		return nil, nil
	}
	s.setPendingAckDeadline(msg, ackDeadline)

	// Report the binding to IPAM. Like the DNS queue above, this must not fail
	// the request: the client is entitled to its ACK, and the reconciler
	// replays any observation that was missed.
	s.observeLease(observed, bound)

	// Log event.
	if s.eventLogger != nil {
		_ = s.eventLogger.LogDHCPEvent(dhcpinternal.EventAck, sc.ID, mac, requestedIP.String(), "ACK sent")
	}

	return resp, nil
}

// applyServerIdentifier sets the RFC 2131 Server Identifier (option 54) on a
// DHCPOFFER/DHCPACK. WithServerIP only sets siaddr, so without this a client
// has no server identifier to quote back in its DHCPREQUEST. A non-IPv4 server
// address is left alone rather than emitting a malformed option.
func applyServerIdentifier(resp *dhcpv4.DHCPv4, serverIP net.IP) {
	if sid := serverIP.To4(); sid != nil {
		resp.Options.Update(dhcpv4.OptServerIdentifier(sid))
	}
}

// isInfrastructureAddress reports whether ip is one of the DHCP server's own
// served addresses or the scope's configured gateway. Such addresses are never
// a legitimate client binding, so no REQUEST state may bind them.
func (s *Server) isInfrastructureAddress(sc *scope.Scope, ip net.IP) (bool, string) {
	for _, own := range s.serverIPs {
		if own != nil && own.Equal(ip) {
			return true, fmt.Sprintf("IP %s is a DHCP server address", ip)
		}
	}
	if sc != nil && sc.Router != "" {
		if r := net.ParseIP(sc.Router); r != nil && r.Equal(ip) {
			return true, fmt.Sprintf("IP %s is the scope gateway", ip)
		}
	}
	// The subnet's network and broadcast addresses are never a host binding.
	//
	// A generated pool excludes them (UsableHostRange), but an operator-typed
	// range does not have to: validation permits start_ip = network address and
	// end_ip = broadcast. Nothing else on the request path skips them either, so
	// a client could bind either one. RFC 3021 /31 and /32 have no broadcast and
	// no reserved network address, so they are left alone.
	if sc != nil && sc.Subnet != "" {
		if _, ipNet, err := net.ParseCIDR(sc.Subnet); err == nil {
			ones, bits := ipNet.Mask.Size()
			if bits == 32 && ones < 31 {
				if ip.Equal(ipNet.IP) {
					return true, fmt.Sprintf("IP %s is the subnet's network address", ip)
				}
				broadcast := make(net.IP, len(ipNet.IP))
				copy(broadcast, ipNet.IP)
				for i := range broadcast {
					broadcast[i] |= ^ipNet.Mask[i]
				}
				if ip.Equal(broadcast) {
					return true, fmt.Sprintf("IP %s is the subnet's broadcast address", ip)
				}
			}
		}
	}
	return false, ""
}

// buildNAKWithMsg builds a NAK response and logs the rejection reason. Unlike
// returning an error, this lets the caller send a proper NAK to the client
// (with the server identifier option set) instead of a silent failure.
func (s *Server) buildNAKWithMsg(req *dhcpv4.DHCPv4, serverIP net.IP, message string) *dhcpv4.DHCPv4 {
	nak, err := s.buildNAK(req, serverIP, message)
	if err != nil {
		slog.Error("DHCP: failed to build NAK", "error", err)
		return nil
	}
	return nak
}

// releaseClientKey returns the identity a RELEASE claims, in the same
// canonical form the lease row stores. An absent option 61 yields "" so the
// caller can distinguish "no identity offered" from "a different identity".
func releaseClientKey(msg *dhcpv4.DHCPv4) string {
	raw := msg.Options.Get(dhcpv4.OptionClientIdentifier)
	if len(raw) == 0 {
		return ""
	}
	return hex.EncodeToString(raw)
}

// HandleRelease handles a DHCP RELEASE message.
func (s *Server) HandleRelease(msg *dhcpv4.DHCPv4) error {
	mac := msg.ClientHWAddr.String()
	clientIP := msg.ClientIPAddr.String()

	// Find lease by MAC.
	l, err := s.leaseMgr.GetLeaseByMAC(mac)
	if err != nil || l == nil {
		return fmt.Errorf("no active lease for MAC %s", mac)
	}

	// A RELEASE names the address it is giving back in ciaddr. Releasing a
	// binding the message did not name would let a client that reuses a MAC --
	// a virtual machine cloned from another, a spoofed frame -- free an address
	// that a different identity is still using. The lookup above is by MAC
	// because that is the only identity the shipped lease row carries, so this
	// is the check that keeps the operation scoped to what the client actually
	// claimed: when ciaddr is present and does not match, refuse rather than
	// release someone else's binding.
	if !msg.ClientIPAddr.IsUnspecified() && clientIP != "" && l.IPAddress != clientIP {
		return fmt.Errorf("release names %s but the binding for MAC %s holds %s", clientIP, mac, l.IPAddress)
	}

	// The client-id option is the identity a lease was granted under. Two
	// clients can share a MAC -- a cloned VM, a spoofed frame -- and the one
	// that did not receive the binding must not be able to free it. A RELEASE
	// that names a different client-id than the binding carries is refused and
	// the risk is logged; a RELEASE with no option 61 keeps the MAC-only
	// behaviour, because a client that never sent one cannot be asked for it.
	if clientKey := releaseClientKey(msg); clientKey != "" && l.ClientID != "" && clientKey != l.ClientID {
		slog.Warn("DHCP: RELEASE client-id does not own the binding",
			"mac", mac, "ip", l.IPAddress, "lease_client_id", l.ClientID,
			"release_client_id", clientKey)
		if s.eventLogger != nil {
			_ = s.eventLogger.LogDHCPEvent(dhcpinternal.EventRelease, l.ScopeID, mac, l.IPAddress,
				"release refused: client-id does not own the binding")
		}
		return fmt.Errorf("release client-id %s does not own the binding for MAC %s", clientKey, mac)
	}

	// The facts caller is an explicit opt-in branch. Once configured, every
	// RELEASE must use it; identity or facts failure is returned directly and
	// never falls back to the legacy mutation.
	var released *lease.Lease
	if cfg, spaceID, useFacts, err := s.resolveLeaseFactSpace(l.ScopeID, l.IPAddress); err != nil {
		return err
	} else if useFacts {
		released, err = cfg.Caller.ReleaseLease(context.Background(), "", cfg.Source, spaceID, l.ID)
		if err != nil {
			return fmt.Errorf("dhcp lease facts mutation: %w", err)
		}
		if released == nil {
			return errors.New("dhcp lease facts mutation: caller returned no released lease")
		}
	} else if cfg := s.releaseFacts; cfg != nil {
		if cfg.Caller == nil || cfg.ResolveSpaceID == nil || strings.TrimSpace(cfg.Source) == "" {
			return errors.New("dhcp release facts mutation: caller, source, and space resolver are required")
		}
		spaceID, err := cfg.ResolveSpaceID(l.ScopeID, l.IPAddress)
		if err != nil {
			return fmt.Errorf("dhcp release facts mutation: resolve space identity: %w", err)
		}
		if strings.TrimSpace(spaceID) == "" {
			return errors.New("dhcp release facts mutation: resolved space ID is required")
		}
		released, err = cfg.Caller.ReleaseLease(context.Background(), "", cfg.Source, spaceID, l.ID)
		if err != nil {
			return fmt.Errorf("dhcp release facts mutation: %w", err)
		}
		if released == nil {
			return errors.New("dhcp release facts mutation: caller returned no released lease")
		}
	} else {
		// Default path: preserve the shipped SQLite Manager mutation exactly.
		if err := s.leaseMgr.ReleaseLease(l.ID); err != nil {
			return err
		}
	}

	// The row now says "released", and the mirror has to say the same. It is
	// the state the client has just told us it no longer wants; leaving the
	// mirror holding a live binding would keep the address out of the pool on
	// the other node forever. The opt-in caller returns its committed snapshot;
	// the legacy path keeps its existing post-mutation reread.
	if released != nil {
		s.replicateLeaseState(released)
	} else {
		s.replicateLeaseStateAfterRelease(l.ID)
	}

	// A RELEASE is the client saying it no longer holds the address, so the
	// IPAM view must stop reporting it as in use. This is independent of the
	// scope's DNSUpdates flag: that flag governs whether a DNS name exists,
	// not whether the address is in use. Both legacy and opt-in observers run
	// only after their authoritative mutation has committed.
	if released != nil {
		s.observeLease(LeaseObservedRelease, released)
	} else {
		s.observeLease(LeaseObservedRelease, l)
	}

	// Log event.
	if s.eventLogger != nil {
		_ = s.eventLogger.LogDHCPEvent(dhcpinternal.EventRelease, l.ScopeID, mac, clientIP, "lease released")
	}

	return nil
}

// HandleDecline handles a DHCP DECLINE message.
//
// DECLINE means the client found the offered address already in use, so the
// address must be taken out of the pool for a quarantine period. Merely
// relabelling an existing lease was not enough: the availability query only
// looked at 'active' leases, so the declined address was handed to the next
// client immediately, producing a decline loop across the scope.
//
// A DECLINE can also arrive for an address this server has no lease for (a
// statically configured host, or a conflict reported by a peer), so a
// quarantine tombstone is written in that case rather than dropping the report.
func (s *Server) HandleDecline(msg *dhcpv4.DHCPv4) error {
	mac := msg.ClientHWAddr.String()
	requestedIP := msg.RequestedIPAddress()
	if requestedIP == nil || requestedIP.IsUnspecified() {
		requestedIP = msg.ClientIPAddr
	}
	if requestedIP == nil || requestedIP.IsUnspecified() {
		return fmt.Errorf("no IP in DECLINE")
	}

	// The declined address itself identifies the scope.
	scopeID := ""
	if sc, err := s.scopeMgr.FindScopeByIP(requestedIP.String()); err == nil {
		scopeID = sc.ID
	} else {
		// Without a scope we cannot write a tombstone (dhcp_leases.scope_id is
		// a foreign key), so there is nothing safe to record.
		slog.Warn("DHCP: DECLINE for an address outside every scope, not quarantined",
			"mac", mac, "ip", requestedIP)
		return nil
	}

	var quarantined *lease.Lease
	var quarantineErr error
	if cfg, spaceID, useFacts, err := s.resolveLeaseFactSpace(scopeID, requestedIP.String()); err != nil {
		return err
	} else if useFacts {
		existing, lookupErr := s.leaseMgr.GetHeldLeaseByIP(requestedIP.String())
		if lookupErr != nil {
			return lookupErr
		}
		switch {
		case existing != nil && (existing.Status == lease.LeaseStatusActive || existing.Status == lease.LeaseStatusOffered):
			quarantined, quarantineErr = cfg.Caller.DeclineLease(context.Background(), "", cfg.Source, spaceID, existing.ID, time.Hour)
		case existing == nil:
			tombstoneID := stableDeclineTombstoneID(cfg.Source, scopeID, requestedIP.String(), mac)
			quarantined, quarantineErr = cfg.Caller.DeclineTombstone(context.Background(), "", cfg.Source, spaceID,
				tombstoneID, scopeID, requestedIP.String(), mac, time.Hour)
		default:
			// Repeated reports for an address already quarantined remain
			// idempotent in the legacy state machine; they do not create a second
			// facts transition for the same generation.
			quarantined, quarantineErr = s.leaseMgr.QuarantineIP(scopeID, requestedIP.String(), mac)
		}
	} else {
		quarantined, quarantineErr = s.leaseMgr.QuarantineIP(scopeID, requestedIP.String(), mac)
	}
	if quarantineErr != nil {
		return quarantineErr
	}
	// The quarantine has to reach the mirror too. It is a promise in the
	// negative: this address must not be handed out. A mirror that never heard
	// it would offer the very address the client just reported as taken.
	s.replicateLeaseState(quarantined)

	// Report the DECLINE to IPAM using the address from the message, not from
	// the lease: a DECLINE can arrive for an address this server never leased
	// (a statically configured host, or a conflict reported by a peer), and in
	// that case there is no lease row to read the address from.
	s.observeLeaseFields(LeaseObservedDecline, "", scopeID, requestedIP.String(), mac, "")

	// Log conflict.
	if s.eventLogger != nil {
		_ = s.eventLogger.LogDHCPEvent(dhcpinternal.EventDecline, scopeID, mac, requestedIP.String(), "client declined IP")
	}

	return nil
}

func stableDeclineTombstoneID(source, scopeID, ip, mac string) string {
	bucket := time.Now().UTC().Truncate(time.Hour).Format(time.RFC3339)
	sum := sha256.Sum256([]byte(strings.Join([]string{source, scopeID, ip, mac, bucket}, "|")))
	return "dhcp-decline-" + hex.EncodeToString(sum[:])
}

// HandleInform handles a DHCP INFORM message.
func (s *Server) HandleInform(msg *dhcpv4.DHCPv4, ifaceName string, serverIP net.IP) (*dhcpv4.DHCPv4, error) {
	mac := msg.ClientHWAddr.String()

	// Find matching scope.
	sc, err := s.findScope(msg, ifaceName)
	if err != nil {
		return nil, fmt.Errorf("no matching scope: %w", err)
	}

	// Build option map.
	optionMap, err := s.optionMgr.BuildOptionMapForScope(sc.ID, "")
	if err != nil {
		slog.Warn("DHCP: failed to build option map for INFORM", "error", err)
		optionMap = make(map[int]string)
	}

	// Add scope-level defaults.
	if _, ok := optionMap[option.OptionSubnetMask]; !ok && sc.SubnetMask != "" {
		optionMap[option.OptionSubnetMask] = sc.SubnetMask
	}
	if _, ok := optionMap[option.OptionRouter]; !ok && sc.Router != "" {
		optionMap[option.OptionRouter] = sc.Router
	}
	if _, ok := optionMap[option.OptionDNSServers]; !ok && sc.DNSServers != "" {
		optionMap[option.OptionDNSServers] = sc.DNSServers
	}
	if _, ok := optionMap[option.OptionDomainName]; !ok && sc.DomainName != "" {
		optionMap[option.OptionDomainName] = sc.DomainName
	}

	// Get requested options.
	var requestedOptions []dhcpv4.OptionCode
	if prl := msg.ParameterRequestList(); prl != nil {
		requestedOptions = prl
	}

	dhcpOptions := option.BuildOptions(sc.ID, "", requestedOptions, optionMap)

	// Build ACK response (INFORM ACK does not include lease time or IP).
	resp, err := dhcpv4.NewReplyFromRequest(msg,
		dhcpv4.WithMessageType(dhcpv4.MessageTypeAck),
		dhcpv4.WithServerIP(serverIP),
	)
	if err != nil {
		return nil, fmt.Errorf("building INFORM ACK: %w", err)
	}

	for _, opt := range dhcpOptions {
		resp.Options.Update(opt)
	}

	// RFC 2131 §4.3.1 requires the Server Identifier (option 54) in DHCPOFFER
	// and DHCPACK. WithServerIP only sets siaddr (the next-server field).
	applyServerIdentifier(resp, serverIP)

	// Log event.
	if s.eventLogger != nil {
		_ = s.eventLogger.LogDHCPEvent(dhcpinternal.EventInform, sc.ID, mac, msg.ClientIPAddr.String(), "INFORM ACK sent")
	}

	return resp, nil
}

// withdrawOwnOffer releases this server's never-committed offer hold for the
// transaction the message belongs to. A failure is logged rather than
// returned: the packet still gets no reply, and the hold expires on its own.
func (s *Server) withdrawOwnOffer(msg *dhcpv4.DHCPv4) {
	if s.leaseMgr == nil {
		return
	}
	mac := msg.ClientHWAddr.String()
	xid := msg.TransactionID.String()
	n, err := s.leaseMgr.WithdrawOfferHold(mac, xid)
	if err != nil {
		slog.Warn("DHCP: could not withdraw the offer hold for a client that selected another server",
			"mac", mac, "xid", xid, "error", err)
		return
	}
	if n > 0 {
		slog.Debug("DHCP: withdrew the offer hold for a client that selected another server",
			"mac", mac, "xid", xid, "withdrawn", n)
	}
}

// reserveForTransaction prefers the transaction-aware reservation and falls
// back to the plain one for stores that do not record a transaction.
func (s *Server) reserveForTransaction(scopeID, ip, mac, hostname, xid string) (*lease.Lease, error) {
	if xid == "" {
		return s.leaseMgr.ReserveAddress(scopeID, ip, mac, hostname)
	}
	if tx, ok := s.leaseMgr.(interface {
		ReserveAddressForTransaction(scopeID, ip, mac, hostname, xid string) (*lease.Lease, error)
	}); ok {
		return tx.ReserveAddressForTransaction(scopeID, ip, mac, hostname, xid)
	}
	return s.leaseMgr.ReserveAddress(scopeID, ip, mac, hostname)
}

// findScope finds the matching scope for a DHCP message.
func (s *Server) findScope(msg *dhcpv4.DHCPv4, ifaceName string) (*scope.Scope, error) {
	// Try relay agent IP first.
	if msg.GatewayIPAddr != nil && !msg.GatewayIPAddr.IsUnspecified() {
		sc, err := s.scopeMgr.FindScopeByIP(msg.GatewayIPAddr.String())
		if err == nil {
			return sc, nil
		}
	}

	// Try client IP.
	if msg.ClientIPAddr != nil && !msg.ClientIPAddr.IsUnspecified() {
		sc, err := s.scopeMgr.FindScopeByIP(msg.ClientIPAddr.String())
		if err == nil {
			return sc, nil
		}
	}

	// Try requested IP.
	if reqIP := msg.RequestedIPAddress(); reqIP != nil && !reqIP.IsUnspecified() {
		sc, err := s.scopeMgr.FindScopeByIP(reqIP.String())
		if err == nil {
			return sc, nil
		}
	}

	// Try server interface IP.
	if serverIP, ok := s.serverIPs[ifaceName]; ok {
		sc, err := s.scopeMgr.FindScopeByIP(serverIP.String())
		if err == nil {
			return sc, nil
		}
	}

	return nil, fmt.Errorf("no matching scope found")
}

// ipInRange checks if an IP is within the range [start, end].
// Uses proper numeric comparison by converting IPv4 addresses to their
// 4-byte representation and comparing byte-by-byte.
func ipInRange(ip, start, end net.IP) bool {
	ip4 := ip.To4()
	start4 := start.To4()
	end4 := end.To4()
	if ip4 == nil || start4 == nil || end4 == nil {
		return false
	}
	return bytesCompare(ip4, start4) >= 0 && bytesCompare(ip4, end4) <= 0
}

// bytesCompare compares two net.IP (4-byte) values lexicographically.
// Returns -1 if a < b, 0 if a == b, 1 if a > b.
func bytesCompare(a, b net.IP) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}
