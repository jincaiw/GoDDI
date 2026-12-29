// Package federation authenticates explicitly bound accounts. Credentials
// and one-time browser flows are process-local. A restart closes access.
package federation

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/jincaiw/GoDDI/internal/config"
)

var ErrDenied = errors.New("identity or group membership not verified")

type discovery struct {
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	oauth    oauth2.Config
}
type flow struct {
	state, nonce, verifier string
	expires                time.Time
}
type Identity struct {
	subject, token, user string
	expiry               time.Time
}

func (i Identity) User() string       { return i.user }
func (i Identity) Expires() time.Time { return i.expiry }

type ticket struct {
	identity Identity
	expires  time.Time
}
type Service struct {
	cfg         config.SSOConfig
	client      *http.Client
	roles       map[string][]string
	users       map[string]bool
	discoveryMu sync.Mutex
	provider    *discovery
	mu          sync.Mutex
	starts      map[string]flow
	tickets     map[string]ticket
	sessions    map[string]Identity
}

func New(cfg config.SSOConfig, client *http.Client) (*Service, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	roles, err := cfg.RoleMappings()
	if err != nil {
		return nil, err
	}
	// Redirects could forward client authentication or bearer credentials to
	// a different origin. All protocol endpoints must be explicitly discovered.
	c := &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	if client != nil {
		c.Transport = client.Transport
	}
	s := &Service{cfg: cfg, client: c, roles: roles, users: map[string]bool{}, starts: map[string]flow{}, tickets: map[string]ticket{}, sessions: map[string]Identity{}}
	for _, user := range cfg.Subjects {
		s.users[user] = true
	}
	return s, nil
}
func (s *Service) Bound(user string) bool { return s != nil && s.users[user] }
func (s *Service) Groups() []string {
	var groups []string
	if s != nil {
		for name := range s.roles {
			groups = append(groups, name)
		}
	}
	slices.Sort(groups)
	return groups
}

// Ceiling is an intersection input. Never treat an absent mapping as
// unrestricted, including when the issuer is unavailable.
func (s *Service) Ceiling(user string, groups []string) map[string]bool {
	out := map[string]bool{}
	if !s.Bound(user) {
		return out
	}
	for _, g := range groups {
		for _, role := range s.roles[g] {
			out[role] = true
		}
	}
	return out
}

func (s *Service) discover(ctx context.Context) (*discovery, error) {
	s.discoveryMu.Lock()
	defer s.discoveryMu.Unlock()
	if s.provider != nil {
		return s.provider, nil
	}
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, s.client), s.cfg.Authority)
	if err != nil {
		return nil, ErrDenied
	}
	var metadata struct {
		Keys string `json:"jwks_uri"`
	}
	if err = p.Claims(&metadata); err != nil {
		return nil, ErrDenied
	}
	for _, endpoint := range []string{metadata.Keys, p.Endpoint().AuthURL, p.Endpoint().TokenURL, p.UserInfoEndpoint()} {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return nil, ErrDenied
		}
	}
	scopes := []string{oidc.ScopeOpenID}
	for _, scope := range strings.FieldsFunc(s.cfg.Scopes, func(r rune) bool { return r == ',' || r == ' ' }) {
		if scope != "offline_access" && !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	s.provider = &discovery{p, p.Verifier(&oidc.Config{ClientID: s.cfg.ClientID}), oauth2.Config{ClientID: s.cfg.ClientID, ClientSecret: s.cfg.ClientSecret, RedirectURL: s.cfg.RedirectURL, Endpoint: p.Endpoint(), Scopes: scopes}}
	return s.provider, nil
}

func (s *Service) prune(now time.Time) {
	for id, v := range s.starts {
		if !now.Before(v.expires) {
			delete(s.starts, id)
		}
	}
	for id, v := range s.tickets {
		if !now.Before(v.expires) {
			delete(s.tickets, id)
		}
	}
	for id, v := range s.sessions {
		if !now.Before(v.expiry) {
			delete(s.sessions, id)
		}
	}
}

// Begin binds the browser's host-only cookie and a separate state value to
// this code exchange. Neither one is the PKCE verifier.
func (s *Service) Begin(ctx context.Context) (string, string, error) {
	p, err := s.discover(ctx)
	if err != nil {
		return "", "", err
	}
	f := flow{oauth2.GenerateVerifier(), oauth2.GenerateVerifier(), oauth2.GenerateVerifier(), time.Now().Add(5 * time.Minute)}
	key := oauth2.GenerateVerifier()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(time.Now())
	if len(s.starts) >= 1024 {
		return "", "", ErrDenied
	}
	s.starts[key] = f
	return key, p.oauth.AuthCodeURL(f.state, oidc.Nonce(f.nonce), oauth2.S256ChallengeOption(f.verifier)), nil
}

func (s *Service) Exchange(ctx context.Context, cookie, state, code string) (Identity, error) {
	s.mu.Lock()
	f, ok := s.starts[cookie]
	delete(s.starts, cookie)
	s.mu.Unlock()
	if !ok || state != f.state || code == "" || len(code) > 8192 || !time.Now().Before(f.expires) {
		return Identity{}, ErrDenied
	}
	p, err := s.discover(ctx)
	if err != nil {
		return Identity{}, err
	}
	ctx = oidc.ClientContext(ctx, s.client)
	token, err := p.oauth.Exchange(ctx, code, oauth2.VerifierOption(f.verifier))
	if err != nil || token.AccessToken == "" || len(token.AccessToken) > 32<<10 || !strings.EqualFold(token.Type(), "Bearer") {
		return Identity{}, ErrDenied
	}
	raw, _ := token.Extra("id_token").(string)
	id, err := p.verifier.Verify(ctx, raw)
	if err != nil || id.Issuer != s.cfg.Authority || id.Nonce != f.nonce || id.Subject == "" || id.IssuedAt.After(time.Now().Add(time.Minute)) || id.IssuedAt.Before(time.Now().Add(-6*time.Minute)) {
		return Identity{}, ErrDenied
	}
	var claims struct {
		Authorized string `json:"azp"`
	}
	if id.Claims(&claims) != nil || ((len(id.Audience) > 1 || claims.Authorized != "") && claims.Authorized != s.cfg.ClientID) {
		return Identity{}, ErrDenied
	}
	if id.AccessTokenHash != "" && id.VerifyAccessToken(token.AccessToken) != nil {
		return Identity{}, ErrDenied
	}
	user := s.cfg.Subjects[id.Subject]
	if user == "" {
		return Identity{}, ErrDenied
	}
	until := time.Now().Add(30 * time.Minute)
	if id.Expiry.Before(until) {
		until = id.Expiry
	}
	if !token.Expiry.IsZero() && token.Expiry.Before(until) {
		until = token.Expiry
	}
	return Identity{id.Subject, token.AccessToken, user, until}, nil
}

// Ticket is an opaque, one-use handoff to the same-origin console. Neither
// the upstream bearer token nor a GoDDI JWT is ever sent on a redirect.
func (s *Service) Ticket(i Identity) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(time.Now())
	if len(s.tickets) >= 1024 || !time.Now().Before(i.expiry) {
		return "", ErrDenied
	}
	key := oauth2.GenerateVerifier()
	s.tickets[key] = ticket{i, time.Now().Add(time.Minute)}
	return key, nil
}
func (s *Service) Consume(cookie string) (Identity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tickets[cookie]
	delete(s.tickets, cookie)
	if !ok || !time.Now().Before(t.expires) || !time.Now().Before(t.identity.expiry) {
		return Identity{}, ErrDenied
	}
	return t.identity, nil
}

func (s *Service) Verify(ctx context.Context, i Identity) (map[string]bool, error) {
	if s == nil || i.user == "" || i.user != s.cfg.Subjects[i.subject] || !time.Now().Before(i.expiry) {
		return nil, ErrDenied
	}
	p, err := s.discover(ctx)
	if err != nil {
		return nil, err
	}
	info, err := p.provider.UserInfo(oidc.ClientContext(ctx, s.client), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: i.token, TokenType: "Bearer", Expiry: i.expiry}))
	if err != nil || info.Subject != i.subject {
		return nil, ErrDenied
	}
	var data struct {
		Groups []string `json:"groups"`
	}
	if info.Claims(&data) != nil || len(data.Groups) > 4096 {
		return nil, ErrDenied
	}
	cap := s.Ceiling(i.user, data.Groups)
	if len(cap) == 0 {
		return nil, ErrDenied
	}
	return cap, nil
}

func (s *Service) Attach(sid string, i Identity) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(time.Now())
	if len(s.sessions) >= 4096 || sid == "" || !time.Now().Before(i.expiry) {
		return ErrDenied
	}
	s.sessions[sid] = i
	return nil
}

func (s *Service) Forget(sid string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, sid)
}

func (s *Service) Recheck(ctx context.Context, sid, user string) (map[string]bool, error) {
	if s == nil {
		return nil, ErrDenied
	}
	s.mu.Lock()
	i, ok := s.sessions[sid]
	s.mu.Unlock()
	if !ok || i.user != user {
		return nil, ErrDenied
	}
	// Never continue from cached group membership if UserInfo is unavailable.
	grants, err := s.Verify(ctx, i)
	if err != nil {
		return nil, err
	}
	// UserInfo is a network round-trip. A logout or concurrent revocation
	// while waiting must take precedence over a late positive response.
	s.mu.Lock()
	current, ok := s.sessions[sid]
	s.mu.Unlock()
	if !ok || current != i || !time.Now().Before(current.expiry) {
		return nil, ErrDenied
	}
	return grants, nil
}

func (s *Service) SameOrigin(origin string) bool {
	return s != nil && origin != "" && origin == strings.TrimSuffix(s.cfg.RedirectURL, config.OIDCCallback)
}
