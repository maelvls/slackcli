// Package users looks up and lists workspace members, opens DMs with
// them, and resolves the user IDs referenced by messages through an
// on-disk cache.
package users

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/maelvls/slackcli/internal/jsonx"
	"github.com/maelvls/slackcli/internal/slack/enrich"
	"github.com/maelvls/slackcli/internal/slackapi"
)

// CompactUser is the user shape the CLI prints.
type CompactUser struct {
	ID string `json:"id"`
	// Name is the handle (Slack's "username").
	Name        string `json:"name,omitempty"`
	RealName    string `json:"real_name,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Email       string `json:"email,omitempty"`
	// EmailVerified is false when the user was looked up by an email
	// address that Slack hides on this member, so that nothing confirmed
	// the address (see GetUserOptions.AllowUnverifiedEmail); nil, and not
	// printed, otherwise.
	EmailVerified *bool  `json:"email_verified,omitempty"`
	Title         string `json:"title,omitempty"`
	TZ            string `json:"tz,omitempty"`
	// IsBot and Deleted are nil when Slack did not say.
	IsBot   *bool `json:"is_bot,omitempty"`
	Deleted *bool `json:"deleted,omitempty"`
	// DMID is the ID of the existing DM with this user (ListUsers only).
	DMID        string `json:"dm_id,omitempty"`
	StatusText  string `json:"status_text,omitempty"`
	StatusEmoji string `json:"status_emoji,omitempty"`
	// StatusExpiration is a Unix time in seconds; 0 means the status does
	// not expire.
	StatusExpiration int64 `json:"status_expiration,omitempty"`
	// OOOMessage is the out-of-office message of the profile, when Slack
	// gives it (the people search does).
	OOOMessage string `json:"ooo_message,omitempty"`
}

// ToCompactUser converts a raw Slack user object (users.info, users.list).
func ToCompactUser(u map[string]any) CompactUser {
	profile := jsonx.Map(u["profile"])
	out := CompactUser{
		ID:          jsonx.Str(u["id"]),
		Name:        jsonx.Str(u["name"]),
		RealName:    jsonx.Str(u["real_name"]),
		DisplayName: jsonx.Str(profile["display_name"]),
		Email:       jsonx.Str(profile["email"]),
		Title:       jsonx.Str(profile["title"]),
		TZ:          jsonx.Str(u["tz"]),
		StatusText:  jsonx.Str(profile["status_text"]),
		StatusEmoji: jsonx.Str(profile["status_emoji"]),
		OOOMessage:  jsonx.Str(profile["ooo_message"]),
	}
	if out.RealName == "" {
		out.RealName = jsonx.Str(profile["real_name"])
	}
	if b, ok := u["is_bot"].(bool); ok {
		out.IsBot = &b
	}
	if b, ok := u["deleted"].(bool); ok {
		out.Deleted = &b
	}
	// Slack keeps the expiration of a status that is gone: without a
	// status it means nothing.
	if n, ok := jsonx.Int64(profile["status_expiration"]); ok && (out.StatusText != "" || out.StatusEmoji != "") {
		out.StatusExpiration = n
	}
	return out
}

func nextCursor(resp map[string]any) string {
	return jsonx.GetStr(resp, "response_metadata", "next_cursor")
}

const (
	defaultListLimit = 200
	maxListLimit     = 1000
	// listPageSize is the users.list page size ListUsers asks for, as
	// Slack recommends.
	listPageSize = 200
	// minFilteredPageSize is the smallest page asked for when bots are
	// left out. How many members of a page are bots is not known in
	// advance: asking for exactly the number of users still wanted would
	// end in a series of calls for 3, 2, then 1 member, each of them
	// counting against the rate limit of users.list.
	minFilteredPageSize = 50
	// cursorOffsetPrefix marks a ListUsers cursor that resumes inside a
	// users.list page: "offset-<n>:<Slack cursor>".
	cursorOffsetPrefix = "offset-"
)

// ListOptions selects a page of users.
type ListOptions struct {
	// Limit is the number of users to return: 0 means 200; values are
	// clamped to 1..1000.
	Limit int
	// Cursor is the NextCursor of the previous page. It is opaque: not
	// always a cursor that users.list itself would accept.
	Cursor string
	// IncludeBots also lists bot users.
	IncludeBots bool
}

// UsersPage is one page of the user directory, as printed by `user list`.
type UsersPage struct {
	Users []CompactUser `json:"users"`
	// NextCursor is the cursor of the next page ("" when the directory is
	// exhausted).
	NextCursor string `json:"next_cursor,omitempty"`
}

// encodeCursor builds the cursor that resumes offset members into the
// users.list page that slackCursor yields. Slack's cursors only move by
// whole pages, while a listing stops wherever its limit is reached.
func encodeCursor(slackCursor string, offset int) string {
	if offset == 0 {
		return slackCursor
	}
	return cursorOffsetPrefix + strconv.Itoa(offset) + ":" + slackCursor
}

func decodeCursor(cursor string) (slackCursor string, offset int, err error) {
	rest, ok := strings.CutPrefix(cursor, cursorOffsetPrefix)
	if !ok {
		return cursor, 0, nil
	}
	n, slackCursor, ok := strings.Cut(rest, ":")
	offset, convErr := strconv.Atoi(n)
	if !ok || convErr != nil || offset < 0 {
		return "", 0, fmt.Errorf("invalid cursor %q: pass the next_cursor value of the previous page", cursor)
	}
	return slackCursor, offset, nil
}

// ListUsers lists workspace members (users.list), deactivated ones
// included, each with the ID of the caller's existing DM with them when
// there is one.
func ListUsers(ctx context.Context, client *slackapi.Client, opts ListOptions) (UsersPage, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	limit = min(limit, maxListLimit)
	cursor, skip, err := decodeCursor(opts.Cursor)
	if err != nil {
		return UsersPage{}, err
	}
	listed := func(m map[string]any) bool {
		return jsonx.Str(m["id"]) != "" && (opts.IncludeBots || !jsonx.Bool(m["is_bot"]))
	}

	dms := make(chan map[string]string, 1)
	go func() { dms <- dmChannels(ctx, client) }()

	page := UsersPage{}
paging:
	for {
		// Ask for what is still wanted, but not for a handful of members
		// at a time when some of them will be filtered out: the listing
		// can stop, and later resume, in the middle of a page.
		size := limit - len(page.Users)
		if !opts.IncludeBots {
			size = max(size, minFilteredPageSize)
		}
		params := map[string]any{"limit": min(size, listPageSize)}
		if cursor != "" {
			params["cursor"] = cursor
		}
		resp, err := client.API(ctx, "users.list", params)
		if err != nil {
			return UsersPage{}, err
		}
		members := jsonx.Maps(resp["members"])
		// The cursor Slack returned with the last page fetched is the only
		// correct place to resume from: "" once the directory is exhausted.
		next := nextCursor(resp)
		if next == cursor {
			next = ""
		}
		page.NextCursor = next
		for i := min(skip, len(members)); i < len(members); i++ {
			if !listed(members[i]) {
				continue
			}
			page.Users = append(page.Users, ToCompactUser(members[i]))
			if len(page.Users) < limit {
				continue
			}
			// Full: resume right after this member, unless nothing is
			// left of this page.
			if slices.ContainsFunc(members[i+1:], listed) {
				page.NextCursor = encodeCursor(cursor, i+1)
			}
			break paging
		}
		if next == "" {
			break
		}
		// A resumed page may be shorter than the one the offset was
		// counted in: what is left to skip carries over.
		cursor, skip = next, max(skip-len(members), 0)
	}

	dmByUser := <-dms
	if err := ctx.Err(); err != nil {
		return UsersPage{}, err
	}
	for i := range page.Users {
		page.Users[i].DMID = dmByUser[page.Users[i].ID]
	}
	return page, nil
}

// dmChannels maps user IDs to the caller's DM channel with them. It is an
// enrichment: when DMs cannot be listed (missing im:read scope, Enterprise
// Grid restrictions) the result is simply incomplete.
func dmChannels(ctx context.Context, client *slackapi.Client) map[string]string {
	out := map[string]string{}
	cursor := ""
	for {
		params := map[string]any{"types": "im", "limit": 1000}
		if cursor != "" {
			params["cursor"] = cursor
		}
		resp, err := client.API(ctx, "conversations.list", params)
		if err != nil {
			return out
		}
		for _, ch := range jsonx.Maps(resp["channels"]) {
			id, user := jsonx.Str(ch["id"]), jsonx.Str(ch["user"])
			if id != "" && user != "" {
				out[user] = id
			}
		}
		next := nextCursor(resp)
		if next == "" || next == cursor {
			return out
		}
		cursor = next
	}
}

// GetUserOptions changes what GetUser accepts.
type GetUserOptions struct {
	// AllowUnverifiedEmail accepts, for an email address that browser
	// credentials look up with Slack's people search, the one member the
	// search finds and nobody else, when users.info hides that member's
	// email so that the address cannot be confirmed (the lookup is
	// otherwise an *AmbiguousError). The user is then returned with
	// EmailVerified set to false. It is for showing a user, never for
	// acting on one: ResolveUserID, ResolveUserIDs and
	// GetDMChannelForUsers do not accept such a match.
	AllowUnverifiedEmail bool
}

// GetUser returns one user, given a user ID, an email address, a
// "@handle" or a display name (see ResolveUserID).
func GetUser(ctx context.Context, client *slackapi.Client, input string, opts GetUserOptions) (CompactUser, error) {
	found, err := lookupAll(ctx, client, []string{input}, lookupOptions{unverifiedEmail: opts.AllowUnverifiedEmail})
	if err != nil {
		return CompactUser{}, err
	}
	// A lookup by email or by directory scan already has the whole user.
	if found[0].raw != nil {
		u := ToCompactUser(found[0].raw)
		if found[0].unverified {
			u.EmailVerified = new(bool)
		}
		return u, nil
	}
	resp, err := client.API(ctx, "users.info", map[string]any{"user": found[0].id})
	if err != nil {
		return CompactUser{}, fmt.Errorf("looking up user %s: %w", found[0].id, err)
	}
	u := jsonx.Map(resp["user"])
	if jsonx.Str(u["id"]) == "" {
		return CompactUser{}, fmt.Errorf("looking up user %s: users.info returned no user", found[0].id)
	}
	return ToCompactUser(u), nil
}

// MarkDeactivated sets Deleted to true on the users that lack it and are
// deactivated, from users.info (through the cache of ResolveByID): Slack's
// people search lists deactivated members without saying so. It is an
// enrichment: it returns the IDs of the users it could not check (a rate
// limit, a failed users.info), whose Deleted stays unset like that of an
// active member, for the caller to warn about; the error is non-nil only
// when the command must be abandoned.
func MarkDeactivated(ctx context.Context, client *slackapi.Client, list []CompactUser, opts ResolveOptions) (unchecked []string, err error) {
	var ids []string
	for _, u := range list {
		if u.Deleted == nil {
			ids = append(ids, u.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	// ResolveByID's own warning is about names left as bare IDs, which is
	// not what is missing here: the caller says it instead.
	quiet, _ := enrich.Collect(ctx)
	byID, err := ResolveByID(quiet, client, ids, opts)
	if err != nil {
		return nil, err
	}
	for i := range list {
		u, ok := byID[list[i].ID]
		switch {
		case !ok:
			if list[i].Deleted == nil {
				unchecked = append(unchecked, list[i].ID)
			}
		// Only a deactivated member is marked: "deleted": false on every
		// other result would say nothing a reader needs.
		case list[i].Deleted == nil && u.Deleted != nil && *u.Deleted:
			list[i].Deleted = u.Deleted
		}
	}
	return unchecked, nil
}

// maxGroupDMUsers is Slack's limit on the users of a group DM.
const maxGroupDMUsers = 8

// DMChannel is the conversation opened by GetDMChannelForUsers, as printed
// by `user dm-open`.
type DMChannel struct {
	UserIDs []string `json:"user_ids"`
	// ChannelID is the conversation, under the name every other command
	// uses for a channel ID.
	ChannelID string `json:"channel_id"`
	// DMChannelID is ChannelID under its former name, kept for the
	// scripts that read it.
	DMChannelID string `json:"dm_channel_id"`
	// ChannelType is "dm" for one user, "group_dm" for several.
	ChannelType string `json:"channel_type"`
	// AlreadyOpen is Slack's conversations.open "already_open" flag: true
	// when the conversation was already open for the caller, false when
	// this call opened it (created it, or reopened a closed one).
	AlreadyOpen bool `json:"already_open"`
}

// GetDMChannelForUsers opens (or reuses) the DM with one user, or the
// group DM with several (at most 8). Users are given as for ResolveUserID;
// blank and duplicate entries are ignored.
func GetDMChannelForUsers(ctx context.Context, client *slackapi.Client, inputs []string) (DMChannel, error) {
	var wanted []string
	for _, in := range inputs {
		if in = strings.TrimSpace(in); in != "" {
			wanted = append(wanted, in)
		}
	}
	if len(wanted) == 0 {
		return DMChannel{}, errors.New("at least one user is required: pass user IDs (U…), emails or @handles")
	}
	if len(wanted) > maxGroupDMUsers {
		return DMChannel{}, fmt.Errorf("Slack supports a maximum of %d users in a group DM (got %d)", maxGroupDMUsers, len(wanted))
	}

	found, err := lookupAll(ctx, client, wanted, lookupOptions{})
	if err != nil {
		return DMChannel{}, err
	}
	var ids []string
	seen := map[string]bool{}
	for _, f := range found {
		if !seen[f.id] {
			seen[f.id] = true
			ids = append(ids, f.id)
		}
	}

	resp, err := client.API(ctx, "conversations.open", map[string]any{"users": strings.Join(ids, ",")})
	if err != nil {
		return DMChannel{}, fmt.Errorf("opening a DM with %s: %w", strings.Join(ids, ","), err)
	}
	channelID := jsonx.GetStr(resp, "channel", "id")
	if channelID == "" {
		return DMChannel{}, errors.New("conversations.open returned no channel")
	}
	channelType := "group_dm"
	if strings.HasPrefix(channelID, "D") {
		channelType = "dm"
	}
	return DMChannel{UserIDs: ids, ChannelID: channelID, DMChannelID: channelID, ChannelType: channelType, AlreadyOpen: jsonx.Bool(resp["already_open"])}, nil
}
