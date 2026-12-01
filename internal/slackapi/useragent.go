package slackapi

import (
	"os"
	"runtime"
	"strings"

	"github.com/maelvls/slackcli/internal/appinfo"
)

// The applications a browser session can be imported from (Auth.Client).
const (
	ClientDesktop = "desktop" // Slack Desktop
	ClientChrome  = "chrome"
	ClientBrave   = "brave"
	ClientFirefox = "firefox"
	ClientCurl    = "curl" // "auth parse-curl": whichever browser it was copied from
	ClientManual  = "manual"
)

// UserAgentEnvSuffix names the variable (SLACKCLI_USER_AGENT) that
// replaces the User-Agent of every request.
const UserAgentEnvSuffix = "USER_AGENT"

// The page of the Slack client, which browser sessions belong to: its
// requests to the Web API of a workspace carry these.
const (
	slackClientOrigin  = "https://app.slack.com"
	slackClientReferer = "https://app.slack.com/"
)

// UserAgentFor returns the User-Agent to send with a's credentials.
//
// A browser session (xoxc token + "d" cookie) is the session of an
// application the user signed in with: Slack Desktop or a browser. Slack
// ties the session to that application and, on an Enterprise Grid with
// session security, signs the user out of the whole session (every
// workspace and organisation of that cookie) when it shows up with a
// User-Agent no browser sends, such as "slackcli/1.2.3". So a browser
// session never gets the program's own User-Agent: it gets the one of the
// application it came from, as current as it can be found.
//
// desktop returns the User-Agent of the installed Slack Desktop ("" if
// unknown); it may be nil. A standard token (xoxb-/xoxp-) belongs to a
// Slack app, and says what it is.
//
// SLACKCLI_USER_AGENT, when set, wins over all of this.
func UserAgentFor(a Auth, desktop func() string) string {
	if v := strings.TrimSpace(os.Getenv(appinfo.EnvName(UserAgentEnvSuffix))); v != "" {
		return v
	}
	if !a.IsBrowser() {
		return appinfo.UserAgent()
	}
	switch a.Client {
	case ClientDesktop, "":
		// A session saved before Client was recorded most likely came from
		// Slack Desktop, the first place the import looks.
		if desktop != nil {
			if ua := desktop(); ua != "" {
				return ua
			}
		}
	}
	if ua := strings.TrimSpace(a.UserAgent); ua != "" {
		return ua
	}
	if a.Client == ClientFirefox {
		return GenericFirefoxUserAgent(runtime.GOOS, "")
	}
	return GenericChromeUserAgent(runtime.GOOS, "")
}

// defaultUserAgent is the User-Agent of a client made without
// WithUserAgent: what UserAgentFor says, without looking for Slack Desktop.
func defaultUserAgent(a Auth) string { return UserAgentFor(a, nil) }

// UserAgent returns the User-Agent the client sends.
func (c *Client) UserAgent() string { return c.userAgent }

// defaultChromeMajor and defaultFirefoxMajor are used when the installed
// version is not known. Chrome has sent "<major>.0.0.0" since its
// User-Agent reduction, so the major version is all there is to know.
const (
	defaultChromeMajor  = "158"
	defaultFirefoxMajor = "146"
)

// GenericChromeUserAgent is the User-Agent of Chrome (major version major,
// or a recent one when "") on goos.
func GenericChromeUserAgent(goos, major string) string {
	if major == "" {
		major = defaultChromeMajor
	}
	platform := "Macintosh; Intel Mac OS X 10_15_7" // frozen by Chrome
	switch goos {
	case "windows":
		platform = "Windows NT 10.0; Win64; x64"
	case "linux":
		platform = "X11; Linux x86_64"
	}
	return "Mozilla/5.0 (" + platform + ") AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + major + ".0.0.0 Safari/537.36"
}

// GenericFirefoxUserAgent is the User-Agent of Firefox (major version
// major, or a recent one when "") on goos.
func GenericFirefoxUserAgent(goos, major string) string {
	if major == "" {
		major = defaultFirefoxMajor
	}
	platform := "Macintosh; Intel Mac OS X 10.15" // frozen by Firefox
	switch goos {
	case "windows":
		platform = "Windows NT 10.0; Win64; x64"
	case "linux":
		platform = "X11; Linux x86_64"
	}
	return "Mozilla/5.0 (" + platform + "; rv:" + major + ".0) Gecko/20100101 Firefox/" + major + ".0"
}
