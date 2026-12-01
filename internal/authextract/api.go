// Package authextract extracts Slack browser-session credentials (xoxc
// tokens + the xoxd "d" cookie) from local applications: Slack Desktop,
// Chrome, Brave and Firefox, plus pasted "Copy as cURL" commands.
//
// This file is the contract the rest of the program relies on; the
// extractors themselves live in the other files of the package.
package authextract

import "errors"

// Team is one signed-in workspace found by an extractor.
type Team struct {
	// URL is the workspace URL, e.g. "https://acme.slack.com/".
	URL string
	// Name is the workspace display name, if known.
	Name string
	// Token is the xoxc- token.
	Token string
}

// Extracted is the result of a successful extraction: at least one team and
// a non-empty, URL-decoded cookie.
type Extracted struct {
	// CookieD is the decoded xoxd- cookie shared by Teams.
	CookieD string
	Teams   []Team
	// Source describes where the credentials came from, for messages
	// (e.g. "Slack Desktop", "Firefox profile default-release").
	Source string
	// Client is the application the session belongs to (slackapi.Client*).
	Client string
	// UserAgent is that application's User-Agent, when the extractor
	// could see it ("" otherwise).
	UserAgent string
	// Paths are the files the credentials were read from, when they came
	// from files.
	Paths SourcePaths
}

// SourcePaths locates the files an extraction read. Unused fields are empty.
type SourcePaths struct {
	// LevelDB is the Local Storage directory (Slack Desktop).
	LevelDB string `json:"leveldb_path,omitempty"`
	// Profile is the browser profile directory (Firefox).
	Profile string `json:"profile_path,omitempty"`
	// Cookies is the cookie database.
	Cookies string `json:"cookies_path,omitempty"`
	// LocalStorage is the local storage database (Firefox).
	LocalStorage string `json:"localstorage_path,omitempty"`
}

// ErrBraveAppleScriptDisabled is returned by Brave when "Allow JavaScript
// from Apple Events" is turned off in Brave.
var ErrBraveAppleScriptDisabled = errors.New(
	"Brave has JavaScript from Apple Events disabled: enable View → Developer → Allow JavaScript from Apple Events, then retry")

// ErrChromeAppleScriptDisabled is returned by Chrome when "Allow JavaScript
// from Apple Events" is turned off in Chrome.
var ErrChromeAppleScriptDisabled = errors.New(
	"Chrome has JavaScript from Apple Events disabled: enable View → Developer → Allow JavaScript from Apple Events, then retry")

// ErrNotFound is returned (possibly wrapped) by an extractor when the
// application is not installed, not running, or holds no Slack session. The
// automatic credential lookup treats it as "try the next source".
var ErrNotFound = errors.New("no Slack session found")
