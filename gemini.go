package main

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"time"
)

const (
	labelGemini5h   = "5-hour limit"
	labelGeminiWeek = "Weekly limit"
)

var (
	errNoAgy         = errors.New("Antigravity CLI not found")
	errNoGeminiLogin = errors.New("no Antigravity login")
)

// agyRunner runs `agy usage --json` and returns its stdout. Overridden in tests.
type agyRunner func(ctx context.Context) ([]byte, error)

func runAgyUsage(ctx context.Context) ([]byte, error) {
	path, err := exec.LookPath("agy")
	if err != nil {
		return nil, errNoAgy
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "usage", "--json").Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("request timed out")
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			msg := strings.ToLower(string(ee.Stderr) + " " + string(out))
			if strings.Contains(msg, "not signed in") ||
				strings.Contains(msg, "login") ||
				strings.Contains(msg, "unauthenticated") ||
				strings.Contains(msg, "unauthorized") {
				return nil, errNoGeminiLogin
			}
		}
		return nil, errors.New("agy usage failed")
	}
	return out, nil
}

type agyUsageOutput struct {
	Status  string `json:"status"`
	Command *struct {
		Name string `json:"name"`
		Data *struct {
			Groups []agyGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type agyGroup struct {
	Name    string      `json:"name"`
	Buckets []agyBucket `json:"buckets"`
}

type agyBucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

func shortGroupName(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	if strings.Contains(lower, "claude") && strings.Contains(lower, "gpt") {
		return "Claude & GPT"
	}
	return strings.TrimSpace(name)
}

func parseAgyUsage(body []byte) ([]window, error) {
	var resp agyUsageOutput
	if json.Unmarshal(body, &resp) != nil || resp.Command == nil || resp.Command.Data == nil {
		return nil, errUnreadable
	}
	if resp.Status != "" && !strings.EqualFold(resp.Status, "SUCCESS") {
		return nil, errUnreadable
	}
	var primary, other []window
	for _, g := range resp.Command.Data.Groups {
		isGemini := strings.Contains(strings.ToLower(g.Name), "gemini")
		prefix := shortGroupName(g.Name)

		var fiveH, weekly, rest []window
		for _, b := range g.Buckets {
			if b.RemainingFraction == nil {
				continue
			}
			used := min(max((1-*b.RemainingFraction)*100, 0), 100)
			var resets time.Time
			if s := strings.TrimSpace(b.ResetTime); s != "" {
				if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
					resets = t
				}
			}
			var label string
			switch b.Window {
			case "5h":
				if isGemini || prefix == "" {
					label = labelGemini5h
				} else {
					label = prefix + " · 5-hour"
				}
				fiveH = append(fiveH, window{Label: label, Used: used, Resets: resets})
			case "weekly":
				if isGemini || prefix == "" {
					label = labelGeminiWeek
				} else {
					label = prefix + " · weekly"
				}
				weekly = append(weekly, window{Label: label, Used: used, Resets: resets})
			default:
				name := strings.TrimSpace(b.Name)
				if name == "" {
					continue
				}
				if !isGemini && prefix != "" {
					label = prefix + " · " + name
				} else {
					label = name
				}
				rest = append(rest, window{Label: label, Used: used, Resets: resets})
			}
		}
		groupWindows := append(append(fiveH, weekly...), rest...)
		if isGemini {
			primary = append(primary, groupWindows...)
		} else {
			other = append(other, groupWindows...)
		}
	}
	return append(primary, other...), nil
}

func fetchGemini(ctx context.Context, run agyRunner) ([]window, error) {
	if run == nil {
		return nil, errNoAgy
	}
	out, err := run(ctx)
	if err != nil {
		return nil, err
	}
	return parseAgyUsage(out)
}
