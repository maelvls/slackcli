package slackapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/maelvls/slackcli/internal/appinfo"
)

const desktopUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 26_6_2) AppleWebKit/537.36 (KHTML, like Gecko) Slack/4.52.178 Chrome/152.0.7977.130 Electron/44.4.5 Safari/537.36 AppleSilicon Sonic Slack_SSB/4.52.178"

func TestUserAgentFor(t *testing.T) {
	t.Setenv("SLACKCLI_USER_AGENT", "")
	desktop := func() string { return desktopUA }
	none := func() string { return "" }
	chrome := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36"
	browser := func(client, ua string) Auth {
		return Auth{Type: AuthBrowser, XoxcToken: "xoxc-1", XoxdCookie: "xoxd-1", Client: client, UserAgent: ua}
	}
	for _, tc := range []struct {
		name    string
		auth    Auth
		desktop func() string
		want    string
	}{
		{"standard token says what it is", Auth{Type: AuthStandard, Token: "xoxp-1"}, desktop, appinfo.UserAgent()},
		{"Slack Desktop session", browser(ClientDesktop, ""), desktop, desktopUA},
		{"session saved before Client was recorded", browser("", ""), desktop, desktopUA},
		{"Slack Desktop gone: what the import saw", browser(ClientDesktop, "Mozilla/5.0 seen"), none, "Mozilla/5.0 seen"},
		{"Slack Desktop gone, nothing seen", browser(ClientDesktop, ""), nil, GenericChromeUserAgent("darwin", "")},
		{"Chrome session: Chrome's own", browser(ClientChrome, chrome), desktop, chrome},
		{"cURL: the browser it came from", browser(ClientCurl, chrome), desktop, chrome},
		{"Firefox, version unknown", browser(ClientFirefox, ""), desktop, GenericFirefoxUserAgent("darwin", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := UserAgentFor(tc.auth, tc.desktop)
			if tc.want == GenericChromeUserAgent("darwin", "") || tc.want == GenericFirefoxUserAgent("darwin", "") {
				// The platform part depends on the OS the test runs on.
				if !strings.HasPrefix(got, "Mozilla/5.0 (") || !strings.Contains(got, strings.Split(tc.want, ") ")[1]) {
					t.Errorf("got %q, want the generic %q", got, tc.want)
				}
				return
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBrowserSessionNeverSendsTheProgramUserAgent(t *testing.T) {
	t.Setenv("SLACKCLI_USER_AGENT", "")
	for _, client := range []string{"", ClientDesktop, ClientChrome, ClientBrave, ClientFirefox, ClientCurl, ClientManual} {
		ua := UserAgentFor(Auth{Type: AuthBrowser, Client: client}, nil)
		if !strings.HasPrefix(ua, "Mozilla/5.0 ") || strings.Contains(ua, appinfo.Name) {
			t.Errorf("client %q: User-Agent %q", client, ua)
		}
	}
}

func TestUserAgentEnvOverride(t *testing.T) {
	t.Setenv("SLACKCLI_USER_AGENT", "  Custom/1.0  ")
	for _, a := range []Auth{{Type: AuthStandard, Token: "xoxp-1"}, {Type: AuthBrowser, Client: ClientDesktop}} {
		if got := UserAgentFor(a, func() string { return desktopUA }); got != "Custom/1.0" {
			t.Errorf("%s: got %q", a.Type, got)
		}
	}
}

func TestBrowserCallLooksLikeTheSlackClient(t *testing.T) {
	t.Setenv("SLACKCLI_USER_AGENT", "")
	var got http.Header
	c := browserClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, `{"ok":true}`)
	}, WithUserAgent(desktopUA))
	if _, err := c.API(context.Background(), "auth.test", nil); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"User-Agent": desktopUA,
		"Origin":     "https://app.slack.com",
		"Referer":    "https://app.slack.com/",
		"Accept":     "*/*",
	}
	for k, v := range want {
		if got.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, got.Get(k), v)
		}
	}
}

func TestStandardCallKeepsTheProgramUserAgent(t *testing.T) {
	t.Setenv("SLACKCLI_USER_AGENT", "")
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)
	c := New(Auth{Type: AuthStandard, Token: "xoxb-1"}, "", WithBaseURL(srv.URL))
	if _, err := c.API(context.Background(), "auth.test", nil); err != nil {
		t.Fatal(err)
	}
	if got.Get("User-Agent") != appinfo.UserAgent() || got.Get("Origin") != "" || got.Get("Referer") != "" {
		t.Errorf("headers = %v", got)
	}
}

func TestAuthorizeGivesFileRequestsTheSessionUserAgent(t *testing.T) {
	c := New(Auth{Type: AuthBrowser, XoxcToken: "xoxc-1", XoxdCookie: "xoxd-1"}, "https://acme.slack.com", WithUserAgent(desktopUA))
	req := httptest.NewRequest(http.MethodGet, "https://files.slack.com/files-pri/T1-F1/x.png", nil)
	c.Authorize(req)
	if req.Header.Get("User-Agent") != desktopUA || req.Header.Get("Referer") != "https://app.slack.com/" {
		t.Errorf("headers = %v", req.Header)
	}
}
