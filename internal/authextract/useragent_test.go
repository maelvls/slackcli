package authextract

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	ua171 = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Slack/4.52.171 Chrome/152.0.7977.130 Electron/44.4.5 Safari/537.36 Sonic Slack_SSB/4.52.171"
	ua178 = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Slack/4.52.178 Chrome/152.0.7977.130 Electron/44.4.5 Safari/537.36 Sonic Slack_SSB/4.52.178"
)

func writeSlackLog(t *testing.T, home, name, content string) {
	t.Helper()
	dir := filepath.Join(home, ".config", "Slack", "logs", "default")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDesktopUserAgentFromLogsTakesTheNewestVersion(t *testing.T) {
	home := t.TempDir()
	writeSlackLog(t, home, "browser1.log", "[11/18] info: {\n  \"userAgent\": \""+ua178+"\"\n}\n")
	writeSlackLog(t, home, "browser2.log", "  \"userAgent\": \""+ua171+"\"\nnoise Slack_SSB/ without a user agent\n")
	h := &host{goos: "linux", home: home, getenv: func(string) string { return "" }}
	if got := h.desktopUserAgentFromLogs(); got != ua178 {
		t.Errorf("got %q", got)
	}
}

func TestDesktopUserAgentIsCachedOnceTheLogsAreGone(t *testing.T) {
	home, cache := t.TempDir(), t.TempDir()
	h := &host{goos: "linux", home: home, getenv: func(string) string { return "" }}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	if got := h.desktopUserAgent(context.Background(), cache, now); got != "" {
		t.Fatalf("no logs, no cache: got %q", got)
	}
	writeSlackLog(t, home, "browser.log", `"userAgent": "`+ua171+`"`)
	if got := h.desktopUserAgent(context.Background(), cache, now); got != ua171 {
		t.Fatalf("got %q", got)
	}
	// The logs are rotated away: the cache still knows.
	if err := os.RemoveAll(filepath.Join(home, ".config", "Slack", "logs")); err != nil {
		t.Fatal(err)
	}
	if got := h.desktopUserAgent(context.Background(), cache, now.Add(time.Hour)); got != ua171 {
		t.Errorf("from the cache: got %q", got)
	}
	// Past its lifetime, with nothing newer in the logs, the last one seen
	// is kept.
	if got := h.desktopUserAgent(context.Background(), cache, now.Add(48*time.Hour)); got != ua171 {
		t.Errorf("stale cache: got %q", got)
	}
	// A newer Slack logged its User-Agent: it replaces the cached one once
	// the cache is stale.
	writeSlackLog(t, home, "browser.log", `"userAgent": "`+ua178+`"`)
	if got := h.desktopUserAgent(context.Background(), cache, now.Add(96*time.Hour)); got != ua178 {
		t.Errorf("after the update: got %q", got)
	}
	var c desktopUACache
	b, _ := os.ReadFile(filepath.Join(cache, "slack-desktop-user-agent.json"))
	if err := json.Unmarshal(b, &c); err != nil || c.UserAgent != ua178 {
		t.Errorf("cache file = %s (%v)", b, err)
	}
}

func TestDesktopUserAgentFollowsTheInstalledVersion(t *testing.T) {
	// The plist of the installed Slack is only read on macOS: here the
	// substitution itself is checked.
	got := withVersions(
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 26_6_2) AppleWebKit/537.36 (KHTML, like Gecko) Slack/4.52.171 Chrome/152.0.7977.130 Electron/44.4.5 Safari/537.36 AppleSilicon Sonic Slack_SSB/4.52.171",
		"4.53.2", "45.0.1", "26_7")
	want := "Mozilla/5.0 (Macintosh; Intel Mac OS X 26_7) AppleWebKit/537.36 (KHTML, like Gecko) Slack/4.53.2 Chrome/152.0.7977.130 Electron/45.0.1 Safari/537.36 AppleSilicon Sonic Slack_SSB/4.53.2"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if got := withVersions(ua171, "", "", ""); got != ua171 {
		t.Errorf("nothing to change: got %q", got)
	}
}

func TestCompareVersions(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"4.52.178", "4.52.171", 1},
		{"4.52.9", "4.52.10", -1},
		{"4.52", "4.52.0", 0},
		{"", "1", -1},
		{"1", "", 1},
	} {
		if got := compareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestParseCurlKeepsTheBrowserUserAgent(t *testing.T) {
	chrome := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36"
	for name, input := range map[string]string{
		"header":       `curl 'https://acme.slack.com/api/x' -H 'user-agent: ` + chrome + `' -b 'd=xoxd-abc' --data-raw 'token=xoxc-1-2'`,
		"--user-agent": `curl "https://acme.slack.com/api/x" --user-agent "` + chrome + `" -H "Cookie: d=xoxd-abc" --data-raw "token=xoxc-1-2"`,
	} {
		e, err := ParseCurl(input)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if e.UserAgent != chrome || e.Client != "curl" {
			t.Errorf("%s: user agent %q, client %q", name, e.UserAgent, e.Client)
		}
	}
	e, err := ParseCurl(`curl 'https://acme.slack.com/api/x' -b 'd=xoxd-abc' --data-raw 'token=xoxc-1-2'`)
	if err != nil || e.UserAgent != "" {
		t.Errorf("no User-Agent in the command: %q, %v", e.UserAgent, err)
	}
}
