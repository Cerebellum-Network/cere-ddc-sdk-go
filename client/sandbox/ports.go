package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/cerebellum-network/cere-ddc-sdk-go/client"
)

// Port visibilities (Port.Visibility): who may reach a port of a sandbox at
// the sandbox ingress, https://<port>-<sandbox id>.<sandbox domain>.
const (
	// PortPrivate, every port's default: only a caller with a connect token
	// for the sandbox and port (Sandbox.ConnectToken) or a DDC access token
	// for the sandbox's bucket (in X-Auth-Token).
	PortPrivate = "private"
	// PortPublic: anyone who knows the port's URL, with no platform
	// credential; the app behind it must do its own authentication.
	PortPublic = "public"
)

// Where the sandbox ingress reads a connect token: the header, else the query
// parameter, else a cookie of the query parameter's name (which the ingress
// sets from the query parameter, so that a page's own requests carry it).
const (
	HeaderConnectToken = "X-Sandbox-Token"
	QueryConnectToken  = "sbx_token"
)

// Port is who may reach one port of a sandbox from outside. The sandbox
// ingress relays HTTP and WebSocket, not raw TCP, and only while the sandbox
// runs.
type Port struct {
	// Port is 1 to 65535.
	Port int `json:"port"`
	// Visibility is PortPrivate or PortPublic.
	Visibility string `json:"visibility"`
}

// checkPorts checks a port list as the API does: at most MaxPorts, each port
// 1 to 65535 and private or public, no port twice.
func checkPorts(ports []Port) error {
	if len(ports) > MaxPorts {
		return fmt.Errorf("sandbox: %d ports: a sandbox lists at most %d", len(ports), MaxPorts)
	}
	seen := make(map[int]bool, len(ports))
	for _, p := range ports {
		if p.Port < 1 || p.Port > 65535 {
			return fmt.Errorf("sandbox: port %d: want 1 to 65535", p.Port)
		}
		if p.Visibility != PortPrivate && p.Visibility != PortPublic {
			return fmt.Errorf("sandbox: port %d: visibility %q: want %q or %q", p.Port, p.Visibility,
				PortPrivate, PortPublic)
		}
		if seen[p.Port] {
			return fmt.Errorf("sandbox: port %d is listed twice", p.Port)
		}
		seen[p.Port] = true
	}
	return nil
}

// SetPorts replaces the sandbox's whole port list and updates sb from the
// API's answer; an empty list makes every port private. The sandbox ingress
// applies it within 5 seconds, to new requests; a connection already open
// stays open. A starting sandbox may be changed; an ended one answers
// CodeNotRunning. It does not send the API's optional expected list, so a
// caller that reads sb.Ports, edits it and writes it back overwrites a change
// made elsewhere in between.
func (sb *Sandbox) SetPorts(ctx context.Context, ports []Port) error {
	if err := checkPorts(ports); err != nil {
		return err
	}
	if ports == nil {
		ports = []Port{} // the API refuses a body without "ports"
	}
	body := struct {
		Ports []Port `json:"ports"`
	}{Ports: ports}
	c, err := sb.api()
	if err != nil {
		return err
	}
	var out Sandbox
	if err := c.Do(ctx, &client.Request{Method: http.MethodPut, Path: sb.path("/ports"), JSON: body}, &out); err != nil {
		return err
	}
	if out.ID == "" {
		return errors.New("sandbox: set ports: the API answered no sandbox")
	}
	sb.update(&out)
	return nil
}

// ConnectTokenRequest asks for a connect token.
type ConnectTokenRequest struct {
	// Port is the one port the token opens, 1 to 65535; 0 opens every port
	// of the sandbox.
	Port int
	// TTL is how long the token is valid, rounded up to whole seconds: 1 s
	// to MaxConnectTokenTTL (24 hours), 0 for DefaultConnectTokenTTL (1
	// hour). A token cannot be revoked before it expires: keep it short.
	TTL time.Duration
}

// validate checks r as the API does.
func (r ConnectTokenRequest) validate() error {
	if r.Port < 0 || r.Port > 65535 {
		return fmt.Errorf("sandbox: connect token port %d: want 1 to 65535, or 0 for every port", r.Port)
	}
	if r.TTL < 0 {
		return errors.New("sandbox: a connect token's TTL must not be negative (0 is the default, 1 hour)")
	}
	if r.TTL > MaxConnectTokenTTL {
		return fmt.Errorf("sandbox: connect token TTL %s: at most %s", r.TTL, MaxConnectTokenTTL)
	}
	return nil
}

// ConnectToken opens the private ports of one sandbox (one port, or every
// port) at the sandbox ingress until ExpiresAt, without a DDC access token:
// hand it to whoever should reach the app, a browser for example. Send it in
// the HeaderConnectToken header or, where a header cannot be set (a
// navigation, a WebSocket), as the QueryConnectToken query parameter; the
// ingress removes it before the request reaches the app. It is signed, not
// stored, so it cannot be revoked before it expires.
//
// It is a credential: fmt (every verb) and slog, when it is the logged value,
// never show Token, only what it opens and until when. encoding/json carries
// it, so that it can be handed on, unlike client.StaticToken. So a logger that
// encodes a value as JSON prints it: a slog JSON handler logging a struct or
// slice that holds one, zap's Any, zerolog's Interface.
type ConnectToken struct {
	// Token is the token itself (sbxc_...).
	Token string `json:"token"`
	// ExpiresAt is when the ingress stops taking it.
	ExpiresAt time.Time `json:"expires_at"`
	// Port is the port it opens; 0 for every port.
	Port int `json:"port"`
	// URL is that port's https base URL,
	// https://<port>-<sandbox id>.<sandbox domain>/; empty when Port is 0 or
	// the network names no sandbox domain.
	URL string `json:"url"`
}

// String shows what the token opens and until when, never the token.
func (t ConnectToken) String() string {
	switch {
	case t.Port == 0:
		return fmt.Sprintf("ConnectToken(every port, expires_at=%s)", rfc3339(t.ExpiresAt))
	case t.URL == "":
		return fmt.Sprintf("ConnectToken(port=%d, expires_at=%s)", t.Port, rfc3339(t.ExpiresAt))
	}
	return fmt.Sprintf("ConnectToken(port=%d, url=%s, expires_at=%s)", t.Port, t.URL, rfc3339(t.ExpiresAt))
}

// Format never shows the token, whatever the verb (%s, %v, %+v, %q, %x, ...):
// it writes String as it is, so %q does not quote it and %x does not encode it.
func (t ConnectToken) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, t.String()) }

// LogValue hides the token from log/slog, and leaves out an empty URL as
// String does.
func (t ConnectToken) LogValue() slog.Value {
	attrs := []slog.Attr{slog.Int("port", t.Port)}
	if t.URL != "" {
		attrs = append(attrs, slog.String("url", t.URL))
	}
	return slog.GroupValue(append(attrs, slog.String("expires_at", rfc3339(t.ExpiresAt)))...)
}

var (
	_ fmt.Formatter  = ConnectToken{}
	_ slog.LogValuer = ConnectToken{}
)

// ConnectToken mints a token that opens the sandbox's private ports at the
// sandbox ingress: r.Port, or every port for 0, for r.TTL. A public port
// needs none. Only a token for the sandbox's bucket mints one (another
// bucket's answers client.CodeForbidden); an ended sandbox answers
// CodeNotRunning, and a network with no sandbox ingress CodeNotEnabled.
func (sb *Sandbox) ConnectToken(ctx context.Context, r ConnectTokenRequest) (*ConnectToken, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	c, err := sb.api()
	if err != nil {
		return nil, err
	}
	// port and ttl_s are left out when 0: every port, and the default TTL.
	body := struct {
		Port int   `json:"port,omitempty"`
		TTLS int64 `json:"ttl_s,omitempty"`
	}{Port: r.Port, TTLS: seconds(r.TTL)}
	var out ConnectToken
	err = c.Do(ctx, &client.Request{Method: http.MethodPost, Path: sb.path("/connect-token"), JSON: body}, &out)
	if err != nil {
		return nil, err
	}
	if out.Token == "" {
		return nil, errors.New("sandbox: connect token: the API answered no token")
	}
	return &out, nil
}
