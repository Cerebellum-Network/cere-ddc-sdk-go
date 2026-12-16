package sandbox_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cerebellum-network/cere-ddc-sdk-go/client"
	"github.com/cerebellum-network/cere-ddc-sdk-go/client/sandbox"
)

func TestCreateWithPorts(t *testing.T) {
	f, sbx := newFake(t)
	sb, err := sbx.Create(ctx, sandbox.CreateRequest{Image: "alpine", Ports: []sandbox.Port{
		{Port: 8080, Visibility: sandbox.PortPublic}, {Port: 3000, Visibility: sandbox.PortPrivate}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustJSON(f.creates[0]["ports"]); got != `[{"port":8080,"visibility":"public"},{"port":3000,"visibility":"private"}]` {
		t.Errorf("ports sent as %s", got)
	}
	// The API answers the list sorted by port.
	if got := fmt.Sprint(sb.Ports); got != "[{3000 private} {8080 public}]" {
		t.Errorf("sandbox ports %s", got)
	}
	// An empty list is not sent: every port is private by default.
	if _, err := sbx.Create(ctx, sandbox.CreateRequest{Image: "alpine", Ports: []sandbox.Port{}}); err != nil {
		t.Fatal(err)
	}
	if got := mustJSON(f.creates[1]); got != `{"image":"alpine","runtime":"gvisor"}` {
		t.Errorf("create with no ports: %s", got)
	}
	// MaxPorts distinct ports are taken.
	var most []sandbox.Port
	for i := range sandbox.MaxPorts {
		most = append(most, sandbox.Port{Port: 8000 + i, Visibility: sandbox.PortPrivate})
	}
	if sb, err := sbx.Create(ctx, sandbox.CreateRequest{Image: "alpine", Ports: most}); err != nil || len(sb.Ports) != sandbox.MaxPorts {
		t.Fatalf("%d ports: %v", sandbox.MaxPorts, err)
	}
}

func TestPortsCheckedBeforeSending(t *testing.T) {
	f, sbx := newFake(t)
	sb, err := sbx.Create(ctx, sandbox.CreateRequest{Image: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	tooMany := make([]sandbox.Port, sandbox.MaxPorts+1)
	for i := range tooMany {
		tooMany[i] = sandbox.Port{Port: 8000 + i, Visibility: sandbox.PortPublic}
	}
	n, calls := len(f.creates), len(f.tokens)
	for name, ports := range map[string][]sandbox.Port{
		"port 0":             {{Port: 0, Visibility: sandbox.PortPublic}},
		"port 65536":         {{Port: 65536, Visibility: sandbox.PortPublic}},
		"negative port":      {{Port: -1, Visibility: sandbox.PortPrivate}},
		"no visibility":      {{Port: 8080}},
		"unknown visibility": {{Port: 8080, Visibility: "open"}},
		"upper case":         {{Port: 8080, Visibility: "Public"}},
		"twice":              {{Port: 8080, Visibility: sandbox.PortPublic}, {Port: 8080, Visibility: sandbox.PortPrivate}},
		"too many":           tooMany,
	} {
		if _, err := sbx.Create(ctx, sandbox.CreateRequest{Image: "alpine", Ports: ports}); err == nil ||
			!strings.HasPrefix(err.Error(), "sandbox: ") {
			t.Errorf("create, %s: %v", name, err)
		}
		if err := sb.SetPorts(ctx, ports); err == nil || !strings.HasPrefix(err.Error(), "sandbox: ") {
			t.Errorf("set ports, %s: %v", name, err)
		}
	}
	if len(f.creates) != n || len(f.tokens) != calls {
		t.Errorf("%d creates and %d calls with bad ports reached the API", len(f.creates)-n, len(f.tokens)-calls)
	}
}

func TestSetPorts(t *testing.T) {
	f, sbx := newFake(t)
	sb, err := sbx.Create(ctx, sandbox.CreateRequest{Image: "alpine", Labels: map[string]string{"app": "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(sb.Ports) != 0 {
		t.Fatalf("a sandbox created without ports: %v", sb.Ports)
	}
	err = sb.SetPorts(ctx, []sandbox.Port{{Port: 8080, Visibility: sandbox.PortPublic}, {Port: 22, Visibility: sandbox.PortPrivate}})
	if err != nil {
		t.Fatal(err)
	}
	// The whole list and nothing else: no expected list.
	if got := strings.TrimSpace(f.portBodies[0]); got != `{"ports":[{"port":8080,"visibility":"public"},{"port":22,"visibility":"private"}]}` {
		t.Errorf("body %s", got)
	}
	// sb is the sandbox as the API answered it.
	if got := fmt.Sprint(sb.Ports); got != "[{22 private} {8080 public}]" || !sb.Running() || sb.Labels["app"] != "demo" {
		t.Errorf("after set: %s %s %v", got, sb.Status, sb.Labels)
	}
	// None: every port private, sent as an empty list (a body without
	// ports is refused).
	if err := sb.SetPorts(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(f.portBodies[1]); got != `{"ports":[]}` || len(sb.Ports) != 0 {
		t.Errorf("set none: body %s, ports %v", got, sb.Ports)
	}
	// The fake refuses a port that is not an object with a number, as the
	// API does, rather than panic.
	raw := &client.Request{Method: http.MethodPut, Path: "/v1/sandboxes/" + sb.ID + "/ports",
		JSON: map[string]any{"ports": []any{"8080", map[string]any{"port": "x"}}}}
	if err := sbx.Client().Do(ctx, raw, nil); client.StatusOf(err) != 400 {
		t.Errorf("malformed ports: %v", err)
	}
	// An answer with no sandbox is an error, and sb is left as it was.
	f.answerNone = true
	err = sb.SetPorts(ctx, []sandbox.Port{{Port: 8080, Visibility: sandbox.PortPublic}})
	if err == nil || !strings.Contains(err.Error(), "answered no sandbox") || sb.ID == "" || len(sb.Ports) != 0 {
		t.Errorf("set ports answered {}: %v, sandbox %q ports %v", err, sb.ID, sb.Ports)
	}
	f.answerNone = false
	_ = sb.Terminate(ctx, sandbox.TerminateOptions{})
	err = sb.SetPorts(ctx, []sandbox.Port{{Port: 8080, Visibility: sandbox.PortPublic}})
	if !client.IsCode(err, sandbox.CodeNotRunning) || client.StatusOf(err) != 409 || !sb.Ended() {
		t.Errorf("set ports after the end: %v", err)
	}
	var decoded sandbox.Sandbox
	if err := json.Unmarshal([]byte(`{"id":"sb-1","status":"running","ports":[{"port":8080,"visibility":"public"}]}`), &decoded); err != nil ||
		decoded.Ports[0] != (sandbox.Port{Port: 8080, Visibility: sandbox.PortPublic}) {
		t.Fatalf("decode: %+v %v", decoded.Ports, err)
	}
	if err := decoded.SetPorts(ctx, nil); !errors.Is(err, sandbox.ErrNoService) {
		t.Errorf("SetPorts on a decoded sandbox: %v", err)
	}
	if _, err := decoded.ConnectToken(ctx, sandbox.ConnectTokenRequest{}); !errors.Is(err, sandbox.ErrNoService) {
		t.Errorf("ConnectToken on a decoded sandbox: %v", err)
	}
}

func TestConnectToken(t *testing.T) {
	f, sbx := newFake(t)
	sb, err := sbx.Create(ctx, sandbox.CreateRequest{Image: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	// Every port, for the API's default hour: nothing in the body.
	all, err := sb.ConnectToken(ctx, sandbox.ConnectTokenRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(f.connects[0]); got != `{}` {
		t.Errorf("default body %s", got)
	}
	if !strings.HasPrefix(all.Token, "sbxc_") || all.Port != 0 || all.URL != "" ||
		time.Until(all.ExpiresAt) < 59*time.Minute || time.Until(all.ExpiresAt) > time.Hour {
		t.Errorf("every port: port %d, url %q, expires in %s", all.Port, all.URL, time.Until(all.ExpiresAt))
	}
	// One port; the TTL rounded up to whole seconds.
	one, err := sb.ConnectToken(ctx, sandbox.ConnectTokenRequest{Port: 8080, TTL: 90*time.Second + time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(f.connects[1]); got != `{"port":8080,"ttl_s":91}` {
		t.Errorf("body %s", got)
	}
	if one.Port != 8080 || one.URL != "https://8080-"+sb.ID+".sbx.example/" ||
		time.Until(one.ExpiresAt) < 85*time.Second || time.Until(one.ExpiresAt) > 91*time.Second {
		t.Errorf("one port: port %d, url %q, expires in %s", one.Port, one.URL, time.Until(one.ExpiresAt))
	}
	for ttl, want := range map[time.Duration]string{
		time.Nanosecond:                `{"port":3000,"ttl_s":1}`,
		sandbox.MaxConnectTokenTTL:     `{"port":3000,"ttl_s":86400}`,
		sandbox.DefaultConnectTokenTTL: `{"port":3000,"ttl_s":3600}`,
	} {
		if _, err := sb.ConnectToken(ctx, sandbox.ConnectTokenRequest{Port: 3000, TTL: ttl}); err != nil {
			t.Fatalf("TTL %s: %v", ttl, err)
		}
		if got := strings.TrimSpace(f.connects[len(f.connects)-1]); got != want {
			t.Errorf("TTL %s: body %s, want %s", ttl, got, want)
		}
	}

	// Checked before any call.
	n := len(f.connects)
	for name, r := range map[string]sandbox.ConnectTokenRequest{
		"negative port":     {Port: -1},
		"port 65536":        {Port: 65536},
		"negative TTL":      {TTL: -time.Second},
		"TTL over 24 hours": {TTL: sandbox.MaxConnectTokenTTL + time.Nanosecond},
	} {
		if _, err := sb.ConnectToken(ctx, r); err == nil || !strings.HasPrefix(err.Error(), "sandbox: ") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(f.connects) != n {
		t.Errorf("%d bad requests reached the API", len(f.connects)-n)
	}

	// An answer with no token is an error.
	f.answerNone = true
	if tok, err := sb.ConnectToken(ctx, sandbox.ConnectTokenRequest{Port: 8080}); err == nil ||
		!strings.Contains(err.Error(), "answered no token") || tok != nil {
		t.Errorf("connect token answered {}: %v %v", tok, err)
	}
	f.answerNone = false

	// The API's refusals, none retried.
	calls := len(f.tokens)
	f.noIngress = true
	if _, err := sb.ConnectToken(ctx, sandbox.ConnectTokenRequest{Port: 8080}); !client.IsCode(err, sandbox.CodeNotEnabled) ||
		client.StatusOf(err) != 501 {
		t.Errorf("no sandbox ingress: %v", err)
	}
	f.noIngress, f.forbidden = false, true
	if _, err := sb.ConnectToken(ctx, sandbox.ConnectTokenRequest{Port: 8080}); !client.IsCode(err, client.CodeForbidden) ||
		client.StatusOf(err) != 403 {
		t.Errorf("another bucket's token: %v", err)
	}
	f.forbidden = false
	_ = sb.Terminate(ctx, sandbox.TerminateOptions{})
	calls++
	if _, err := sb.ConnectToken(ctx, sandbox.ConnectTokenRequest{Port: 8080}); !client.IsCode(err, sandbox.CodeNotRunning) ||
		client.StatusOf(err) != 409 {
		t.Errorf("after the end: %v", err)
	}
	if len(f.tokens) != calls+3 {
		t.Errorf("a refused connect token was retried: %d calls", len(f.tokens)-calls)
	}
}

func TestConnectTokenString(t *testing.T) {
	exp := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for tok, want := range map[sandbox.ConnectToken]string{
		{Token: "sbxc_a.very-secret", ExpiresAt: exp}:                                                    "ConnectToken(every port, expires_at=2026-12-14T12:00:00Z)",
		{Token: "sbxc_b.very-secret", Port: 8080, URL: "https://8080-sb-1.sbx.example/", ExpiresAt: exp}: "ConnectToken(port=8080, url=https://8080-sb-1.sbx.example/, expires_at=2026-12-14T12:00:00Z)",
		// A network with no sandbox domain answers no URL.
		{Token: "sbxc_c.very-secret", Port: 8080, ExpiresAt: exp}: "ConnectToken(port=8080, expires_at=2026-12-14T12:00:00Z)",
	} {
		if got := tok.String(); got != want {
			t.Errorf("String: %s, want %s", got, want)
		}
	}
}

func TestConnectTokenLogValue(t *testing.T) {
	exp := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for tok, want := range map[sandbox.ConnectToken]string{
		{Token: "sbxc_a.very-secret", ExpiresAt: exp}:                                                    "[port=0 expires_at=2026-12-14T12:00:00Z]",
		{Token: "sbxc_b.very-secret", Port: 8080, URL: "https://8080-sb-1.sbx.example/", ExpiresAt: exp}: "[port=8080 url=https://8080-sb-1.sbx.example/ expires_at=2026-12-14T12:00:00Z]",
		// A network with no sandbox domain answers no URL.
		{Token: "sbxc_c.very-secret", Port: 8080, ExpiresAt: exp}: "[port=8080 expires_at=2026-12-14T12:00:00Z]",
	} {
		if got := tok.LogValue().String(); got != want {
			t.Errorf("LogValue: %s, want %s", got, want)
		}
	}
}

func TestConnectTokenNeverPrints(t *testing.T) {
	_, sbx := newFake(t)
	sb, err := sbx.Create(ctx, sandbox.CreateRequest{Image: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []sandbox.ConnectTokenRequest{{Port: 8080, TTL: time.Minute}, {}} {
		tok, err := sb.ConnectToken(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		var logged bytes.Buffer
		slog.New(slog.NewJSONHandler(&logged, nil)).Info("minted", "token", tok, "value", *tok)
		slog.New(slog.NewTextHandler(&logged, nil)).Info("minted", "token", tok)
		printed := []string{fmt.Sprint(tok), fmt.Sprint(*tok), tok.String(), logged.String(),
			fmt.Sprintf("%v %+v %#v %s %q %x %d", *tok, *tok, *tok, *tok, *tok, *tok, *tok),
			fmt.Sprintf("%v %+v %#v", tok, tok, []sandbox.ConnectToken{*tok}),
			fmt.Sprintf("%+v", struct{ Token sandbox.ConnectToken }{*tok})}
		for _, out := range printed {
			if strings.Contains(out, "very-secret") || strings.Contains(out, "sbxc_") {
				t.Fatalf("printed: %s", out)
			}
		}
		if want := fmt.Sprintf("port=%d", r.Port); r.Port != 0 && (!strings.Contains(tok.String(), want) ||
			!strings.Contains(tok.String(), tok.URL)) {
			t.Errorf("String %s: want the port and the URL", tok)
		}
		if !strings.Contains(logged.String(), tok.ExpiresAt.UTC().Format(time.RFC3339)) {
			t.Errorf("logged %s: want the expiry", logged.String())
		}
		// JSON carries the token, to hand it on.
		var back sandbox.ConnectToken
		if err := json.Unmarshal([]byte(mustJSON(tok)), &back); err != nil || back.Token != tok.Token ||
			!back.ExpiresAt.Equal(tok.ExpiresAt) || back.URL != tok.URL {
			t.Errorf("JSON round trip: %v %v", back, err)
		}
	}
}
