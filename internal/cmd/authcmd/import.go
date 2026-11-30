package authcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/maelvls/slackcli/internal/appinfo"
	"github.com/maelvls/slackcli/internal/auth"
	"github.com/maelvls/slackcli/internal/authextract"
	"github.com/maelvls/slackcli/internal/clictx"
	"github.com/maelvls/slackcli/internal/cmd/cmdutil"
)

// importedWorkspace is one workspace of an import result.
type importedWorkspace struct {
	WorkspaceURL  string `json:"workspace_url"`
	WorkspaceName string `json:"workspace_name"`
}

// runImport extracts credentials with extract and saves them. The reason
// of a failure is always reported: unlike the automatic lookup, the user
// asked for this source explicitly.
func runImport(ctx context.Context, rt *clictx.Context, source, advice string, extract clictx.Extractor) (*authextract.Extracted, []importedWorkspace, error) {
	if extract == nil {
		return nil, nil, fmt.Errorf("importing from %s is not available", source)
	}
	extracted, err := extract(ctx)
	if err == nil && (extracted == nil || len(extracted.Teams) == 0) {
		err = authextract.ErrNotFound
	}
	switch {
	case errors.Is(err, authextract.ErrBraveAppleScriptDisabled), errors.Is(err, authextract.ErrChromeAppleScriptDisabled):
		return nil, nil, fmt.Errorf("%w (macOS asks for your password the first time)", err)
	case errors.Is(err, authextract.ErrNotFound):
		return nil, nil, fmt.Errorf("could not import from %s: %w. %s", source, withoutSource(source, err), advice)
	case err != nil:
		return nil, nil, fmt.Errorf("could not import from %s: %w", source, withoutSource(source, err))
	}

	var found []importedWorkspace
	for _, team := range extracted.Teams {
		// Same filter as Context.Import: only what is actually saved
		// is reported.
		if u, err := auth.NormalizeURL(team.URL); err == nil && team.Token != "" && extracted.CookieD != "" {
			found = append(found, importedWorkspace{WorkspaceURL: u, WorkspaceName: team.Name})
		}
	}
	if len(found) == 0 {
		return nil, nil, fmt.Errorf("could not import from %s: the credentials found are incomplete. %s", source, advice)
	}
	// An import covers every workspace the application is signed in to, so
	// it does not replace a standard token saved on purpose for one of
	// them: that would change who commands act as.
	kept, err := rt.Import(extracted, false)
	if err != nil {
		return nil, nil, fmt.Errorf("saving the credentials imported from %s: %w", source, err)
	}
	imported := make([]importedWorkspace, 0, len(found))
	for _, w := range found {
		if !slices.Contains(kept, w.WorkspaceURL) {
			imported = append(imported, w)
		}
	}
	// A kept workspace is usually a stored one. It can also be one that is
	// not in the store yet: its standard token is in the predecessor's
	// credentials, whose migration is waiting (the store has warned why).
	// "auth remove" knows nothing of that one.
	creds, _ := rt.Store.Load()
	for _, u := range kept {
		if creds != nil && creds.Find(u) == nil {
			rt.ResultHintf(`the browser session found in %[2]s was not imported for %[1]s: %[4]s has a standard token for that workspace, which could not be migrated yet (the warning says why) and which an import must not replace with a browser session. The workspace is not configured until that migration goes through: fix what the warning says, then run this command again`,
				u, source, appinfo.Name, appinfo.LegacyName)
			continue
		}
		rt.ResultHintf(`%[1]s keeps its standard token (saved with "auth add"); the browser session found in %[2]s was not imported for it. To use the browser session instead, run "%[3]s auth remove %[1]s" and import again`,
			u, source, appinfo.Name)
	}
	hintSharedOrg(rt, source, extracted)
	hintNoDefault(rt)
	return extracted, imported, nil
}

// hintSharedOrg warns when the session imported is also the session of an
// Enterprise Grid organisation. The "d" cookie is one for every workspace
// and organisation the application is signed in to: Slack sees whatever
// is done with it as done by that session, and an organisation with
// session security may sign the user out of all of it when it sees a
// third-party client (it happened: "You've been signed out of Slack").
func hintSharedOrg(rt *clictx.Context, source string, extracted *authextract.Extracted) {
	var orgs []string
	for _, t := range extracted.Teams {
		if u, err := auth.NormalizeURL(t.URL); err == nil && clictx.IsOrgURL(u) {
			orgs = append(orgs, u)
		}
	}
	if len(orgs) == 0 {
		return
	}
	rt.ResultHintf(`the session imported from %[1]s is also signed in to the Enterprise Grid organisation(s) %[2]s: its "d" cookie is the same for every workspace, so Slack sees each request %[3]s makes as made by that session, and an organisation that forbids third-party clients may sign you out of %[1]s altogether. If that matters, keep the organisation out of %[1]s (use it in a browser instead) and import from an application signed in to only the workspaces %[3]s needs; "%[3]s auth remove <url>" forgets one`,
		source, strings.Join(orgs, ", "), appinfo.Name)
}

// withoutSource drops the "<source>: " that an extractor's error starts
// with, which runImport has just said itself ("could not import from Slack
// Desktop: Slack Desktop: no Slack data at …"). The result still wraps err.
func withoutSource(source string, err error) error {
	rest, found := strings.CutPrefix(err.Error(), source+": ")
	if !found {
		return err
	}
	return &rewordedError{msg: rest, err: err}
}

// rewordedError is err under another wording.
type rewordedError struct {
	msg string
	err error
}

func (e *rewordedError) Error() string { return e.msg }
func (e *rewordedError) Unwrap() error { return e.err }

// hintNoDefault tells the user, after credentials were saved, that several
// workspaces are configured and none is the default: in the "hints" of a
// command that prints JSON, on stderr for one that prints text.
func hintNoDefault(rt *clictx.Context) {
	if advice := noDefaultAdvice(rt); advice != "" {
		rt.ResultHintf("%s", advice)
	}
}

// noDefaultAdvice says how to choose a workspace when several are
// configured and none is the default; it is "" otherwise.
func noDefaultAdvice(rt *clictx.Context) string {
	creds, err := rt.Store.Load()
	if err != nil || len(creds.Workspaces) <= 1 || creds.Default() != nil {
		return ""
	}
	return fmt.Sprintf(`no default workspace is set: commands need --workspace "<url-or-unique-substring>" (or SLACK_WORKSPACE_URL) until you choose one with "%s auth set-default <url>"`, appinfo.Name)
}

// importSource is the "source" of an import: the application the
// credentials came from (always set) and the files read, if any.
type importSource struct {
	Name string `json:"name"`
	authextract.SourcePaths
}

// printImported prints the result of an import: {imported, source,
// workspaces}, the same for every application imported from. "workspaces"
// is [] when nothing was imported, so that it can be iterated.
func printImported(rt *clictx.Context, extracted *authextract.Extracted, imported []importedWorkspace) error {
	return cmdutil.PrintList(rt, struct {
		Imported   int                 `json:"imported"`
		Source     importSource        `json:"source"`
		Workspaces []importedWorkspace `json:"workspaces"`
	}{len(imported), importSource{extracted.Source, extracted.Paths}, imported}, "workspaces")
}

func newImportDesktop(rt *clictx.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "import-desktop",
		Short: "Import xoxc token(s) + d cookie from Slack Desktop data (no need to quit Slack)",
		Long: `Import the xoxc token of every workspace Slack Desktop is signed in to,
plus the shared "d" cookie, from Slack Desktop's local data (macOS, Linux,
Windows). Slack does not need to be quit, and nothing is modified.

On macOS the cookie is decrypted with the "Slack Safe Storage" keychain item:
macOS may ask for permission the first time.

A workspace saved with a standard token ("auth add") keeps it: it is skipped,
with a note in "hints". When several workspaces are imported at once and none
was configured before, no default workspace is set: choose one with
"auth set-default", or pass --workspace to every command.

Prints {imported, source: {name, leveldb_path, cookies_path}, workspaces:
[{workspace_url, workspace_name}]}: the number of workspaces imported, where
they came from and the files read, and the workspaces ([] when none).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			extracted, imported, err := runImport(cmd.Context(), rt, "Slack Desktop",
				"Install Slack Desktop and sign in, or import from a browser instead (auth import-chrome, import-brave, import-firefox).",
				rt.Desktop)
			if err != nil {
				return err
			}
			return printImported(rt, extracted, imported)
		},
	}
}

func newImportChrome(rt *clictx.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "import-chrome",
		Short: "Import xoxc/xoxd from a logged-in Slack tab in Google Chrome (macOS)",
		Long: `Import xoxc tokens and the "d" cookie from a logged-in Slack tab in Google
Chrome (macOS only). Chrome must be running with Slack open in a tab.

Requires View → Developer → Allow JavaScript from Apple Events to be enabled
in Chrome. The cookie is read from Chrome's cookie database, decrypted with
the "Chrome Safe Storage" keychain item: macOS may ask for permission.

Prints {imported, source: {name, cookies_path?}, workspaces:
[{workspace_url, workspace_name}]}: the number of workspaces imported, the
browser and the cookie database read (none when the tab gave the cookie),
and the workspaces ([] when none). A workspace saved with a standard token
("auth add") keeps it, with a note in "hints".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			extracted, imported, err := runImport(cmd.Context(), rt, "Chrome",
				"Open Slack in Chrome and make sure you are signed in.", rt.Chrome)
			if err != nil {
				return err
			}
			return printImported(rt, extracted, imported)
		},
	}
}

func newImportBrave(rt *clictx.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "import-brave",
		Short: "Import xoxc/xoxd from a logged-in Slack tab in Brave Browser (macOS)",
		Long: `Import xoxc tokens and the "d" cookie from a logged-in Slack tab in Brave
Browser (macOS only). Brave must be running with Slack open in a tab.

Requires View → Developer → Allow JavaScript from Apple Events to be enabled
in Brave. The cookie is read from Brave's cookie database, decrypted with the
"Brave Safe Storage" keychain item: macOS may ask for permission.

Prints {imported, source: {name, cookies_path?}, workspaces:
[{workspace_url, workspace_name}]}: the number of workspaces imported, the
browser and the cookie database read (none when the tab gave the cookie),
and the workspaces ([] when none). A workspace saved with a standard token
("auth add") keeps it, with a note in "hints".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			extracted, imported, err := runImport(cmd.Context(), rt, "Brave",
				"Open Slack in Brave and make sure you are signed in.", rt.Brave)
			if err != nil {
				return err
			}
			return printImported(rt, extracted, imported)
		},
	}
}

func newImportFirefox(rt *clictx.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "import-firefox",
		Short: "Import xoxc/xoxd from Firefox profile storage (macOS/Linux)",
		Long: `Import xoxc tokens and the "d" cookie from Firefox profile storage (macOS
and Linux). The default profile is tried first, then the others; Firefox does
not need to be quit, and nothing is modified.

Prints {imported, source: {name, profile_path, cookies_path,
localstorage_path}, workspaces: [{workspace_url, workspace_name}]}: the
number of workspaces imported, the profile and files read, and the
workspaces ([] when none). A workspace saved with a standard token ("auth
add") keeps it, with a note in "hints".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			extracted, imported, err := runImport(cmd.Context(), rt, "Firefox",
				"Open https://app.slack.com in Firefox and make sure you are signed in.", rt.Firefox)
			if err != nil {
				return err
			}
			return printImported(rt, extracted, imported)
		},
	}
}

// maxCurlInput bounds what parse-curl reads from standard input.
const maxCurlInput = 4 << 20

func newParseCurl(rt *clictx.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "parse-curl",
		Short: "Paste a Slack API request copied as cURL (extracts xoxc/xoxd and saves locally)",
		Long: fmt.Sprintf(`Read a Slack API request copied as cURL from standard input, extract the
xoxc token and the "d" cookie from it, and save them for its workspace.

In the browser's developer tools, open the Network tab on your workspace,
filter on "/api/", right-click a POST request to
https://<workspace>.slack.com/api/… and choose Copy → Copy as cURL. Then:

  pbpaste | %s auth parse-curl

The command is read from standard input so that the credentials never appear
in the process list or the shell history.

Secrets are saved in the macOS keychain, and elsewhere in the credentials
file, which only your user can read (mode 0600). On macOS, a secret that the
keychain refuses (locked, prompt denied or timed out) is kept in that file
too, in plain text, with a warning on stderr: the command still succeeds, and
"auth whoami" then shows "secrets_storage": "file" for the workspace.

Prints one line of text, not JSON: the workspace the tokens were saved for.`, appinfo.Name),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxCurlInput+1))
			if err != nil {
				return fmt.Errorf("reading the cURL command from standard input: %w", err)
			}
			if len(raw) > maxCurlInput {
				return fmt.Errorf("the input is larger than %d MiB: paste a single cURL command", maxCurlInput>>20)
			}
			if len(bytes.TrimSpace(raw)) == 0 {
				return errors.New("expected a cURL command on standard input (e.g. pbpaste | " + appinfo.Name + " auth parse-curl)")
			}
			parsed, err := authextract.ParseCurl(string(raw))
			if err != nil {
				return err
			}
			// The request was copied from that very workspace: its
			// credentials replace whatever was saved for it.
			if _, err := rt.Import(parsed, true); err != nil {
				return err
			}
			hintNoDefault(rt)
			_, err = fmt.Fprintf(rt.Stdout, "Imported tokens for %s.\n", parsed.Teams[0].URL)
			return err
		},
	}
}
