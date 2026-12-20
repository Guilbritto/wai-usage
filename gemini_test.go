package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

const agyOkBody = `{
  "status": "SUCCESS",
  "command": {
    "name": "usage",
    "data": {
      "groups": [
        {
          "name": "Gemini Models",
          "buckets": [
            {
              "id": "gemini-weekly",
              "name": "Weekly Limit Remaining",
              "window": "weekly",
              "remaining_fraction": 0.9946957230567932,
              "reset_time": "2026-12-27T15:00:13Z"
            },
            {
              "id": "gemini-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 0.9787827730178833,
              "reset_time": "2026-12-20T20:00:13Z"
            }
          ]
        },
        {
          "name": "Claude and GPT models",
          "buckets": [
            {
              "id": "3p-weekly",
              "name": "Weekly Limit Remaining",
              "window": "weekly",
              "remaining_fraction": 1
            },
            {
              "id": "3p-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 0.85
            }
          ]
        }
      ]
    }
  }
}`

func TestParseAgyUsage(t *testing.T) {
	ws, err := parseAgyUsage([]byte(agyOkBody))
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 4 {
		t.Fatalf("got %d windows: %v", len(ws), ws)
	}
	wantLabels := []string{
		labelGemini5h,
		labelGeminiWeek,
		"Claude & GPT · 5-hour",
		"Claude & GPT · weekly",
	}
	for i, want := range wantLabels {
		if ws[i].Label != want {
			t.Errorf("window %d label = %q, want %q", i, ws[i].Label, want)
		}
	}
	if pct(ws[0].Used) != "2%" || pct(ws[1].Used) != "1%" || pct(ws[2].Used) != "15%" || pct(ws[3].Used) != "0%" {
		t.Errorf("used percents = %s %s %s %s", pct(ws[0].Used), pct(ws[1].Used), pct(ws[2].Used), pct(ws[3].Used))
	}
	if !ws[0].Resets.Equal(time.Date(2026, 12, 20, 20, 0, 13, 0, time.UTC)) {
		t.Errorf("5h reset = %v", ws[0].Resets)
	}
	if !ws[1].Resets.Equal(time.Date(2026, 12, 27, 15, 0, 13, 0, time.UTC)) {
		t.Errorf("weekly reset = %v", ws[1].Resets)
	}
	if !ws[2].Resets.IsZero() || !ws[3].Resets.IsZero() {
		t.Errorf("3p resets should be zero: %v %v", ws[2].Resets, ws[3].Resets)
	}

	for _, bad := range []string{"{}", "null", "not json", `{"command":{"name":"usage"}}`, `{"status":"ERROR","command":{"name":"usage","data":{"groups":[]}}}`} {
		if _, err := parseAgyUsage([]byte(bad)); !errors.Is(err, errUnreadable) {
			t.Errorf("%s: got %v, want errUnreadable", bad, err)
		}
	}

	// Clamping out-of-range remaining_fraction and handling unnamed groups / nil fractions.
	clamped, err := parseAgyUsage([]byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"","buckets":[{"window":"5h","remaining_fraction":1.2},{"window":"weekly","remaining_fraction":-0.2},{"window":"5h"}]}]}}}`))
	if err != nil || len(clamped) != 2 {
		t.Fatalf("clamped = %v %v", clamped, err)
	}
	if clamped[0].Label != labelGemini5h || clamped[0].Used != 0 || clamped[1].Label != labelGeminiWeek || clamped[1].Used != 100 {
		t.Errorf("clamped values = %v", clamped)
	}
}

func TestGeminiViewCardAndStates(t *testing.T) {
	ws, err := parseAgyUsage([]byte(agyOkBody))
	if err != nil {
		t.Fatal(err)
	}
	n := view{provider: providerGemini, windows: ws, updated: now}.update(now, loc, zone)
	if n["text"] != "Gemini 2% · 1%" || n["tone"] != "neutral" || n["icon"] != "gauge" {
		t.Fatalf("got %v", n)
	}
	if n["tooltip"] != "Gemini · 5h 2% · Week 1% · resets Dec 20 at 17:00" {
		t.Errorf("tooltip = %q", n["tooltip"])
	}
	ch := children(t, n)
	wantHeading := node{"type": "text", "text": "Gemini (Antigravity)", "style": "heading"}
	if !reflect.DeepEqual(ch[0], wantHeading) {
		t.Errorf("heading = %v, want %v", ch[0], wantHeading)
	}

	// Warning & danger tones follow peak window.
	warn := view{provider: providerGemini, windows: []window{{Label: labelGemini5h, Used: 85}}, updated: now}.update(now, loc, zone)
	if warn["tone"] != "warning" || warn["text"] != "Gemini 85%" {
		t.Errorf("warn = %v", warn)
	}
	danger := view{provider: providerGemini, windows: []window{{Label: labelGemini5h, Used: 100}}, updated: now}.update(now, loc, zone)
	if danger["tone"] != "danger" {
		t.Errorf("danger = %v", danger)
	}

	// Error states specific to Antigravity.
	for _, tc := range []struct {
		err      error
		wantText string
		wantMsg  string
	}{
		{errNoAgy, "Usage", "Install Antigravity CLI (agy) to see your usage."},
		{errNoGeminiLogin, "Usage", "Sign in to Antigravity (agy login) to see your usage."},
		{errUnreadable, "Usage ?", "Unexpected response from Antigravity; the extension may need an update."},
	} {
		got := view{provider: providerGemini, err: tc.err}.update(now, loc, zone)
		if got["text"] != tc.wantText {
			t.Errorf("%v: text = %v, want %q", tc.err, got["text"], tc.wantText)
		}
		c := children(t, got)
		if c[0]["text"] != tc.wantMsg {
			t.Errorf("%v: msg = %v, want %q", tc.err, c[0]["text"], tc.wantMsg)
		}
	}
}

func startBoth(t *testing.T, url string, tok tokenSource, c *http.Client, agy agyRunner) *session {
	t.Helper()
	s := newServer(newSink(), url, c, tok)
	s.agy = agy
	out := s.out.(*sink)
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() { serve(s, pr); close(done) }()
	t.Cleanup(func() { pw.Close() })
	return &session{out, pw, done}
}

func TestSessionFocusedSwitchesProviders(t *testing.T) {
	captureLog(t)
	var claudeHits, agyHits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claudeHits.Add(1)
		io.WriteString(w, okBody)
	}))
	defer ts.Close()
	agy := func(context.Context) ([]byte, error) {
		agyHits.Add(1)
		return []byte(agyOkBody), nil
	}

	s := startBoth(t, ts.URL+usagePath, fakeToken, ts.Client(), agy)
	s.init(t)
	s.out.nextUpdate(t) // loading
	u := s.out.nextUpdate(t)
	if u["text"] != "Claude 16% · 59%" {
		t.Fatalf("initial update = %v", u)
	}
	if claudeHits.Load() != 1 || agyHits.Load() != 0 {
		t.Fatalf("expected only Claude fetched initially, got claude=%d agy=%d", claudeHits.Load(), agyHits.Load())
	}

	// Focus an Antigravity session: switches immediately to loading then Gemini limits.
	s.send(`{"jsonrpc":"2.0","method":"event/session_focused","params":{"agent":"antigravity","session":"s1"}}`)
	var gotGemini node
	for range 4 {
		u = s.out.nextUpdate(t)
		if u["text"] == "Gemini 2% · 1%" {
			gotGemini = u
			break
		}
	}
	if gotGemini == nil {
		t.Fatal("did not receive Gemini update after focusing antigravity session")
	}
	if agyHits.Load() != 1 {
		t.Fatalf("agyHits = %d, want 1", agyHits.Load())
	}

	// Focus a non-session pane (agent: null): keeps Gemini without clearing or refetching.
	s.send(`{"jsonrpc":"2.0","method":"event/session_focused","params":{"agent":null,"session":null}}`)

	// Focus back to Claude: uses cached Claude view immediately without hitting HTTP again.
	s.send(`{"jsonrpc":"2.0","method":"event/session_focused","params":{"agent":"claude","session":"s2"}}`)
	u = s.out.nextUpdate(t)
	if u["text"] != "Claude 16% · 59%" {
		t.Fatalf("back to claude = %v", u)
	}
	s.stop(t)
	if claudeHits.Load() != 1 {
		t.Fatalf("cached Claude should not have refetched, hits = %d", claudeHits.Load())
	}
}

func TestFallbackToGeminiWhenNoClaudeLogin(t *testing.T) {
	captureLog(t)
	noClaude := func(context.Context) (string, error) { return "", errNoLogin }
	agy := func(context.Context) ([]byte, error) { return []byte(agyOkBody), nil }

	s := startBoth(t, "http://127.0.0.1:0"+usagePath, noClaude, http.DefaultClient, agy)
	s.init(t)
	s.out.nextUpdate(t) // loading
	u := s.out.nextUpdate(t)
	s.stop(t)
	if u["text"] != "Gemini 2% · 1%" {
		t.Fatalf("expected Gemini fallback, got %v", u)
	}
}
