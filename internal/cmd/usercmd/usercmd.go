// Package usercmd implements the "user" command.
package usercmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/maelvls/slackcli/internal/clictx"
	"github.com/maelvls/slackcli/internal/cmd/cmdutil"
	"github.com/maelvls/slackcli/internal/jsonx"
	"github.com/maelvls/slackcli/internal/slack/users"
)

// maxListLimit is the most users one `user list` call returns (the
// library clamps to it; the command refuses instead of truncating
// silently).
const maxListLimit = 1000

const userArgHelp = `A user is given as a user ID (U…/W…, no lookup needed), an email address,
a @handle (the "@" is optional), or the exact display name or real name of
a single member. A handle is found with one message search when that member
posted in a conversation you can see (not with a bot token). Otherwise, and
for names, the whole user directory is scanned, which is slow in large
workspaces and fails (rate limited) in huge ones: prefer IDs or emails.
An email is looked up in one call (users.lookupByEmail; with browser
credentials, which may not use it, Slack's people search, each match
confirmed by its email with users.info). Several members matching an email
is an error that lists them. An email that no active member has is looked
for among deactivated members in the directory, given up on after 5000
members (unless the command timeout is off).`

// New returns the "user" command.
func New(rt *clictx.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "user",
		Short: "Workspace user directory",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newListCommand(rt), newSearchCommand(rt), newGetCommand(rt), newOrgChartCommand(rt), newDMOpenCommand(rt))
	return cmd
}

func newListCommand(rt *clictx.Context) *cobra.Command {
	var (
		workspace, cursor string
		limit             int
		includeBots       bool
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List users in the workspace",
		Long: `List users in the workspace, deactivated ones included (they have
"deleted": true).

Prints {"users": […], "next_cursor": …}. Each user has id, name (the
handle), real_name, display_name, email, title, tz, is_bot, deleted,
status_text, status_emoji, status_expiration, and dm_id when you already
have a DM with them. "users" is [] when the page is empty. next_cursor is
present when there are more users: pass it to --cursor.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := cmdutil.CheckLimit(limit, maxListLimit, "use --cursor with next_cursor to get more"); err != nil {
				return err
			}
			ctx := cmd.Context()
			ws := rt.EffectiveWorkspace(workspace)
			payload, err := clictx.WithAutoRefresh(ctx, rt, func() (users.UsersPage, error) {
				r, err := rt.Client(ctx, ws)
				if err != nil {
					return users.UsersPage{}, err
				}
				return users.ListUsers(ctx, r.Client, users.ListOptions{Limit: limit, Cursor: cursor, IncludeBots: includeBots})
			})
			if err != nil {
				return err
			}
			return cmdutil.PrintList(rt, payload, "users")
		},
	}
	clictx.AddWorkspaceFlag(cmd, &workspace)
	cmd.Flags().IntVar(&limit, "limit", 200, fmt.Sprintf("Max users to return (1-%d); bots that are filtered out do not count", maxListLimit))
	cmd.Flags().StringVar(&cursor, "cursor", "", "Pagination cursor: the next_cursor value of the previous page")
	cmd.Flags().BoolVar(&includeBots, "include-bots", false, "Include bot users")
	return cmd
}

func newSearchCommand(rt *clictx.Context) *cobra.Command {
	var (
		workspace string
		limit     int
	)
	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Find users by part of a name, a handle or a title",
		Long: `Find the users a few words designate: part of a name or of a handle, a
title ("jane", "jane doe", "doe engineer"). Use it when you do not know
the exact handle or name that "user get" needs; several words may also be
given as several arguments.

It asks Slack's people search, which answers in one call and ranks the
candidates; it wants whole words or their beginning, spelled right, and
leaves out bots. With a bot token, or where Slack refuses that search, the
user directory is scanned instead for the active members, bots left out,
in whose handle, names, email or title every word is found, ignoring case
and accents: slow in large workspaces. "user get" finds a bot or a
deactivated member by handle, email or ID.

Prints {"users": […], "total": …}, best match first. Each user has id,
name (the handle), real_name, display_name, title, "deleted": true for a
deactivated member (the people search lists them, users.info tells
them apart: one call per member not in the 24h user cache), their status
when they have one (status_text, status_emoji, status_expiration), and
ooo_message when Slack gives one; a directory scan, which leaves
deactivated members out, and an email address looked up as such, add
email and tz, which the people search does not give ("user get <id>"
does). "users" is [] when
nobody matches. total is how many members match, when Slack says: when it
is more than the users listed, make the query more specific or raise
--limit (100 at most): "hints" says so. A directory scan that a rate limit
cut short is reported in "warnings".`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cmdutil.CheckLimit(limit, users.MaxSearchLimit, "make the query more specific instead"); err != nil {
				return err
			}
			query := strings.Join(args, " ")
			ctx := cmd.Context()
			ws := rt.EffectiveWorkspace(workspace)
			payload, err := clictx.WithAutoRefresh(ctx, rt, func() (users.SearchResult, error) {
				r, err := rt.Client(ctx, ws)
				if err != nil {
					return users.SearchResult{}, err
				}
				result, err := users.SearchUsers(ctx, r.Client, query, limit)
				if err != nil || !result.FromPeopleSearch {
					return result, err
				}
				// Slack's people search lists deactivated members
				// without saying so: users.info does.
				unchecked, err := users.MarkDeactivated(ctx, r.Client, result.Users, users.ResolveOptions{})
				if len(unchecked) > 0 {
					result.Warnings = append(result.Warnings, fmt.Sprintf(
						"%d of the users found could not be checked for deactivation (users.info failed or was rate limited): %s may have left; \"user get <id>\" tells",
						len(unchecked), cmdutil.FirstOf(unchecked, 10)))
				}
				return result, err
			})
			if err != nil {
				return err
			}
			for _, w := range payload.Warnings {
				rt.Warnf("%s", w)
			}
			if n := len(payload.Users); payload.Total > n {
				advice := "make the query more specific, or raise --limit"
				if limit == users.MaxSearchLimit {
					advice = "make the query more specific"
				}
				rt.ResultHintf("%d users match %q, the first %d are listed: %s.", payload.Total, query, n, advice)
			}
			return cmdutil.PrintList(rt, payload, "users")
		},
	}
	clictx.AddWorkspaceFlag(cmd, &workspace)
	cmd.Flags().IntVar(&limit, "limit", 20, fmt.Sprintf("Max users to return (1-%d)", users.MaxSearchLimit))
	return cmd
}

func newGetCommand(rt *clictx.Context) *cobra.Command {
	var workspace string
	cmd := &cobra.Command{
		Use:   "get <user>",
		Short: "Get a single workspace user",
		Long: `Get a single workspace user.

` + userArgHelp + `

Prints the user: id, name (the handle), real_name, display_name, email,
title, tz, is_bot, deleted (true for a deactivated member), status_text,
status_emoji and status_expiration (the status, e.g. "Out sick", and
when it ends as a Unix time; absent without a status), and ooo_message
when Slack gives one. Fails when nobody
matches, or when a name designates several members (the error lists
their IDs).

Slack hides the email of many members from browser credentials. When the
people search finds one member, and only one, for an email address, and
Slack hides that member's email, so that nothing can confirm it is theirs,
"user get" still prints that member, with "email_verified": false and a
hint that says so: the match is the search's word only. Check it before
acting on it (the commands that act on a user, such as "channel invite",
"user dm-open" and "search --user", refuse such a match). email_verified
is absent otherwise, which does not mean that an email was checked: a
user given by ID or handle has none either.

The user's manager, manager chain and direct reports are not part of it:
"user org-chart <user>" prints them.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			ws := rt.EffectiveWorkspace(workspace)
			payload, err := clictx.WithAutoRefresh(ctx, rt, func() (users.CompactUser, error) {
				r, err := rt.Client(ctx, ws)
				if err != nil {
					return users.CompactUser{}, err
				}
				// Read-only: a match the people search alone vouches
				// for is shown, marked email_verified: false.
				return users.GetUser(ctx, r.Client, args[0], users.GetUserOptions{AllowUnverifiedEmail: true})
			})
			if err != nil {
				return err
			}
			if payload.EmailVerified != nil && !*payload.EmailVerified {
				rt.ResultHintf("Slack hides this member's email: matched to %q by Slack's people search only, not confirmed by users.info. "+
					"Check that this is the right person before acting on it.", strings.TrimSpace(args[0]))
			}
			return rt.Print(payload)
		},
	}
	clictx.AddWorkspaceFlag(cmd, &workspace)
	return cmd
}

func newOrgChartCommand(rt *clictx.Context) *cobra.Command {
	var (
		workspace              string
		allPeers, refreshUsers bool
	)
	cmd := &cobra.Command{
		Use:   "org-chart [user]",
		Short: "Show who a user reports to, their peers and their direct reports",
		Long: `Show where a user sits in the organisation: their manager and the
manager chain up to the top, their peers (the others under the same
manager) and their direct reports. Without <user>, the caller's own.

` + userArgHelp + `

It asks the org chart of Slack's own profile view
(users.profile.relationships.getOrgChart, read-only), which Enterprise
Grid workspaces fill from their HR directory; it needs browser
credentials. A member Slack knows no manager for (a bot, a guest, the top
of the organisation) has an empty manager_chain, with a hint when nobody
reports to them either.

Prints {"user": …, "manager_chain": […], "peers": […], "direct_reports":
[…]}. manager_chain starts with the user's manager, then that manager's
manager, and so on to the top. Each person has id, real_name, title and
report_count (how many people report to them directly). The lists are []
when empty. With --all-peers, each manager of the chain also has "peers":
the others under their own manager (the wider org at every level), absent
when there are none (at the top).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			ws := rt.EffectiveWorkspace(workspace)
			payload, err := clictx.WithAutoRefresh(ctx, rt, func() (users.OrgChart, error) {
				r, err := rt.Client(ctx, ws)
				if err != nil {
					return users.OrgChart{}, err
				}
				if err := users.RequireBrowserForOrgChart(r.Client); err != nil {
					return users.OrgChart{}, err
				}
				var userID string
				if len(args) == 0 {
					who, err := r.Client.API(ctx, "auth.test", nil)
					if err != nil {
						return users.OrgChart{}, err
					}
					if userID = jsonx.Str(who["user_id"]); userID == "" {
						return users.OrgChart{}, fmt.Errorf("auth.test did not say who you are: pass <user>")
					}
				} else if userID, err = users.ResolveUserID(ctx, r.Client, args[0]); err != nil {
					return users.OrgChart{}, err
				}
				return users.FetchOrgChart(ctx, r.Client, userID, users.OrgChartOptions{
					AllPeers:       allPeers,
					Resolve:        true,
					ResolveOptions: users.ResolveOptions{ForceRefresh: refreshUsers},
				})
			})
			if err != nil {
				return err
			}
			if len(payload.ManagerChain) == 0 && len(payload.DirectReports) == 0 {
				rt.ResultHintf("Slack's org chart has no manager and no direct reports for %s: its profile is not linked to the HR directory (a bot, a guest, or a workspace without org data).", payload.User.ID)
			}
			return cmdutil.PrintList(rt, payload, "manager_chain", "peers", "direct_reports")
		},
	}
	clictx.AddWorkspaceFlag(cmd, &workspace)
	cmd.Flags().BoolVar(&allPeers, "all-peers", false, "Also list the peers of every manager of the chain")
	cmd.Flags().BoolVar(&refreshUsers, "refresh-users", false, "Fetch every name and title again instead of using the 24h user cache")
	return cmd
}

func newDMOpenCommand(rt *clictx.Context) *cobra.Command {
	var workspace string
	cmd := &cobra.Command{
		Use:   "dm-open <users...>",
		Short: "Open or get a DM / group DM channel",
		Long: `Open the DM with one user, or the group DM with several, and print its
channel ID. An existing conversation is reused; nothing is posted.

<users...>: One to 8 other users; the caller is implicit.

` + userArgHelp + `

Prints {"user_ids": […], "channel_id": "D…"|"G…", "dm_channel_id": (the
same), "channel_type": "dm"|"group_dm", "already_open": true|false}. Use
channel_id as the target of other commands; dm_channel_id is its former
name, still printed. already_open is what Slack reports: true when
the conversation was already open for you, false when this call opened it
(a new conversation, or an existing one that was closed).`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			ws := rt.EffectiveWorkspace(workspace)
			payload, err := clictx.WithAutoRefresh(ctx, rt, func() (users.DMChannel, error) {
				r, err := rt.Client(ctx, ws)
				if err != nil {
					return users.DMChannel{}, err
				}
				return users.GetDMChannelForUsers(ctx, r.Client, args)
			})
			if err != nil {
				return err
			}
			return rt.Print(payload)
		},
	}
	clictx.AddWorkspaceFlag(cmd, &workspace)
	return cmd
}
