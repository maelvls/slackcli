package authextract

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/maelvls/slackcli/internal/appinfo"
	"github.com/maelvls/slackcli/internal/slackapi"
)

// The User-Agent of Slack Desktop is that of its Electron, plus the
// version of Slack, e.g.
//
//	Mozilla/5.0 (Macintosh; Intel Mac OS X 26_6_2) AppleWebKit/537.36
//	(KHTML, like Gecko) Slack/4.52.178 Chrome/152.0.7977.130
//	Electron/44.4.5 Safari/537.36 AppleSilicon Sonic Slack_SSB/4.52.178
//
// Slack writes it to its logs ("userAgent": "…") when it starts. Nothing
// else on disk spells it out whole (the Chrome version is only in the
// Electron binary), so it is taken from the logs and kept in a cache file,
// because the logs are rotated away; when Slack is updated, the versions
// read from its Info.plist are put into the last one seen.

var (
	desktopUAPattern  = regexp.MustCompile(`Mozilla/5\.0 \([^)"\n]*\)[^"\n]*? Slack_SSB/([0-9][0-9.]*)`)
	slackVersionRe    = regexp.MustCompile(`\bSlack/[0-9][0-9.]*`)
	slackSSBVersionRe = regexp.MustCompile(`\bSlack_SSB/[0-9][0-9.]*`)
	electronVersionRe = regexp.MustCompile(`\bElectron/[0-9][0-9.]*`)
	macOSVersionRe    = regexp.MustCompile(`Mac OS X [0-9][0-9_]*`)
	plistVersionRe    = func(key string) *regexp.Regexp {
		return regexp.MustCompile(`<key>` + key + `</key>\s*<string>([^<]+)</string>`)
	}
	shortVersionRe  = plistVersionRe("CFBundleShortVersionString")
	bundleVersionRe = plistVersionRe("CFBundleVersion")
)

// desktopUACacheTTL is how long the cached User-Agent is trusted when the
// installed version of Slack cannot be read (outside macOS).
const desktopUACacheTTL = 24 * time.Hour

// maxDesktopLogBytes bounds how much of each log file is read.
const maxDesktopLogBytes = 16 << 20

type desktopUACache struct {
	SlackVersion string    `json:"slack_version,omitempty"`
	UserAgent    string    `json:"user_agent"`
	CheckedAt    time.Time `json:"checked_at"`
}

// DesktopUserAgent returns the User-Agent of the installed Slack Desktop,
// or "" when it cannot be found. It is cheap once cached: it reads the
// cache file and, on macOS, Slack's Info.plist.
func DesktopUserAgent() string {
	h, err := localHost()
	if err != nil {
		return ""
	}
	return h.desktopUserAgent(context.Background(), appinfo.CacheDir(), time.Now())
}

func (h *host) desktopUserAgent(ctx context.Context, cacheDir string, now time.Time) string {
	installed, electron := h.installedSlackVersions()
	cachePath := filepath.Join(cacheDir, "slack-desktop-user-agent.json")
	var cached desktopUACache
	if b, err := os.ReadFile(cachePath); err == nil {
		_ = json.Unmarshal(b, &cached)
	}
	if cached.UserAgent != "" {
		fresh := cached.SlackVersion == installed
		if installed == "" {
			fresh = now.Sub(cached.CheckedAt) < desktopUACacheTTL && !cached.CheckedAt.After(now)
		}
		if fresh {
			return cached.UserAgent
		}
	}

	ua := h.desktopUserAgentFromLogs()
	if compareVersions(desktopUAVersion(cached.UserAgent), desktopUAVersion(ua)) > 0 {
		// Only older logs are left: the cache saw a newer Slack.
		ua = cached.UserAgent
	}
	if ua == "" {
		return ""
	}
	if installed != "" && desktopUAVersion(ua) != installed {
		// Slack was updated since it last logged its User-Agent: its
		// version and Electron's changed, and maybe the system's.
		ua = withVersions(ua, installed, electron, h.macOSVersion(ctx))
	}
	if data, err := json.Marshal(desktopUACache{SlackVersion: installed, UserAgent: ua, CheckedAt: now}); err == nil {
		if os.MkdirAll(cacheDir, 0o700) == nil {
			tmp := cachePath + ".tmp" + strconv.Itoa(os.Getpid())
			if os.WriteFile(tmp, data, 0o600) == nil {
				_ = os.Rename(tmp, cachePath)
			} else {
				_ = os.Remove(tmp)
			}
		}
	}
	return ua
}

// installedSlackVersions reads the version of Slack and of its Electron
// from the application bundle (macOS only; "" elsewhere or when absent).
func (h *host) installedSlackVersions() (slack, electron string) {
	if h.goos != "darwin" {
		return "", ""
	}
	for _, app := range []string{
		"/Applications/Slack.app",
		filepath.Join(h.home, "Applications", "Slack.app"),
	} {
		b, err := os.ReadFile(filepath.Join(app, "Contents", "Info.plist"))
		if err != nil {
			continue
		}
		if m := shortVersionRe.FindSubmatch(b); m != nil {
			slack = strings.TrimSpace(string(m[1]))
		}
		if b, err := os.ReadFile(filepath.Join(app, "Contents", "Frameworks", "Electron Framework.framework", "Resources", "Info.plist")); err == nil {
			if m := bundleVersionRe.FindSubmatch(b); m != nil {
				electron = strings.TrimSpace(string(m[1]))
			}
		}
		if slack != "" {
			return slack, electron
		}
	}
	return "", ""
}

// macOSVersion is the system version as Chromium writes it in the
// User-Agent ("26_6_2"), "" if unknown or not macOS.
func (h *host) macOSVersion(ctx context.Context) string {
	if h.goos != "darwin" || h.run == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	v, err := h.run(ctx, "sw_vers", "-productVersion")
	if err != nil || v == "" {
		return ""
	}
	return strings.ReplaceAll(strings.TrimSpace(v), ".", "_")
}

// desktopUserAgentFromLogs returns the User-Agent of the newest version of
// Slack found in its logs.
func (h *host) desktopUserAgentFromLogs() string {
	dirs, err := h.desktopDataDirs()
	if err != nil {
		return ""
	}
	best := ""
	for _, dir := range dirs {
		for _, pattern := range []string{
			filepath.Join(dir, "logs", "*.log"),
			filepath.Join(dir, "logs", "*", "*.log"),
		} {
			files, _ := filepath.Glob(pattern)
			for _, f := range files {
				if ua := desktopUserAgentInFile(f); ua != "" && compareVersions(desktopUAVersion(ua), desktopUAVersion(best)) > 0 {
					best = ua
				}
			}
		}
	}
	return best
}

// desktopUserAgentInFile returns the User-Agent of the newest version of
// Slack in a log file.
func desktopUserAgentInFile(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	best := ""
	sc := bufio.NewScanner(io.LimitReader(f, maxDesktopLogBytes))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	marker := []byte("Slack_SSB/")
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, marker) {
			continue
		}
		for _, m := range desktopUAPattern.FindAll(line, -1) {
			if ua := string(m); compareVersions(desktopUAVersion(ua), desktopUAVersion(best)) > 0 {
				best = ua
			}
		}
	}
	return best
}

// desktopUAVersion is the Slack version in a Slack Desktop User-Agent.
func desktopUAVersion(ua string) string {
	if m := desktopUAPattern.FindStringSubmatch(ua); m != nil {
		return m[1]
	}
	return ""
}

// withVersions puts the versions of Slack, of Electron and of macOS
// (each only when not "") into a Slack Desktop User-Agent.
func withVersions(ua, slack, electron, macOS string) string {
	if slack != "" {
		ua = slackVersionRe.ReplaceAllLiteralString(ua, "Slack/"+slack)
		ua = slackSSBVersionRe.ReplaceAllLiteralString(ua, "Slack_SSB/"+slack)
	}
	if electron != "" {
		ua = electronVersionRe.ReplaceAllLiteralString(ua, "Electron/"+electron)
	}
	if macOS != "" {
		ua = macOSVersionRe.ReplaceAllLiteralString(ua, "Mac OS X "+macOS)
	}
	return ua
}

// compareVersions compares dotted versions numerically; "" is lowest.
func compareVersions(a, b string) int {
	if a == b {
		return 0
	}
	if a == "" {
		return -1
	}
	if b == "" {
		return 1
	}
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(as), len(bs)); i++ {
		var x, y int
		if i < len(as) {
			x, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			y, _ = strconv.Atoi(bs[i])
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// firefoxUserAgent returns the User-Agent of the installed Firefox, built
// from its version (macOS; "" when unknown).
func (h *host) firefoxUserAgent() string {
	if h.goos != "darwin" {
		return ""
	}
	for _, app := range []string{
		"/Applications/Firefox.app",
		filepath.Join(h.home, "Applications", "Firefox.app"),
	} {
		b, err := os.ReadFile(filepath.Join(app, "Contents", "Info.plist"))
		if err != nil {
			continue
		}
		if m := shortVersionRe.FindSubmatch(b); m != nil {
			major, _, _ := strings.Cut(strings.TrimSpace(string(m[1])), ".")
			if _, err := strconv.Atoi(major); err == nil {
				return slackapi.GenericFirefoxUserAgent(h.goos, major)
			}
		}
	}
	return ""
}
