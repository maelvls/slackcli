package users

import (
	"context"
	"fmt"

	"github.com/maelvls/slackcli/internal/appinfo"
	"github.com/maelvls/slackcli/internal/jsonx"
	"github.com/maelvls/slackcli/internal/slackapi"
)

// OrgPerson is one person of an org chart.
type OrgPerson struct {
	ID       string `json:"id"`
	RealName string `json:"real_name,omitempty"`
	Title    string `json:"title,omitempty"`
	// ReportCount is how many people report directly to this person.
	ReportCount int `json:"report_count"`
	// Peers are the other people under the same manager as this one; set
	// on the managers of OrgChart.ManagerChain with OrgChartOptions.AllPeers.
	Peers []OrgPerson `json:"peers,omitempty"`
}

// OrgChart is where a member sits in the organisation, as `user
// org-chart` prints it.
type OrgChart struct {
	User OrgPerson `json:"user"`
	// ManagerChain lists the user's manager first, then that manager's
	// manager, and so on up to the top of the organisation.
	ManagerChain []OrgPerson `json:"manager_chain"`
	// Peers are the other people who report to the user's manager.
	Peers         []OrgPerson `json:"peers"`
	DirectReports []OrgPerson `json:"direct_reports"`
}

// OrgChartOptions tunes FetchOrgChart.
type OrgChartOptions struct {
	// AllPeers also lists the peers of every manager of the chain.
	AllPeers bool
	// Resolve names the people (real_name, title) with ResolveByID.
	Resolve bool
	// ResolveOptions are passed to ResolveByID.
	ResolveOptions ResolveOptions
}

// RequireBrowserForOrgChart fails, with something to act on, when the
// credentials of client are not browser ones: Slack serves the org chart
// to its own client only.
func RequireBrowserForOrgChart(client *slackapi.Client) error {
	if client.Auth().IsBrowser() {
		return nil
	}
	return fmt.Errorf(`Slack's org chart (users.profile.relationships.getOrgChart) only works with browser session credentials, not with a bot or user token (xoxb-/xoxp-). `+
		`Import browser credentials with "%s auth import-desktop" (also: import-chrome, import-brave, import-firefox), or set SLACK_TOKEN to an xoxc- token together with SLACK_COOKIE_D`, appinfo.Name)
}

type orgLevel struct {
	focus *OrgPerson
	peers []OrgPerson
}

// FetchOrgChart returns the org chart of a member from
// users.profile.relationships.getOrgChart, the read-only and undocumented
// call behind the org chart of the profile in Slack's own client (on
// Enterprise Grid workspaces whose profiles carry a manager field).
//
// It answers with "levels", bottom-up: when the member has direct
// reports, levels[0] has no focus and lists them as its peers; then each
// level's focus is the member, their manager, that manager's manager and
// so on, and its peers are everyone under the same manager as the focus
// (the focus included).
func FetchOrgChart(ctx context.Context, client *slackapi.Client, userID string, opts OrgChartOptions) (OrgChart, error) {
	if err := RequireBrowserForOrgChart(client); err != nil {
		return OrgChart{}, err
	}
	resp, err := client.API(ctx, "users.profile.relationships.getOrgChart", map[string]any{"user": userID})
	if err != nil {
		return OrgChart{}, fmt.Errorf("getting the org chart of %s: %w", userID, err)
	}
	var levels []orgLevel
	for _, raw := range jsonx.Maps(resp["levels"]) {
		level := orgLevel{}
		if f, ok := toOrgPerson(jsonx.Map(raw["focus"])); ok {
			level.focus = &f
		}
		for _, p := range jsonx.Maps(raw["peers"]) {
			if person, ok := toOrgPerson(p); ok {
				level.peers = append(level.peers, person)
			}
		}
		levels = append(levels, level)
	}

	var chart OrgChart
	if len(levels) > 0 && levels[0].focus == nil {
		chart.DirectReports = levels[0].peers
		levels = levels[1:]
	}
	// The chain stops at the first level without a focus: skipping it
	// would print the manager above it as the manager of the level below.
	var chain []orgLevel
	for _, level := range levels {
		if level.focus == nil {
			break
		}
		chain = append(chain, level)
	}
	if len(chain) == 0 || chain[0].focus.ID != userID {
		return OrgChart{}, fmt.Errorf("Slack returned no org chart for %s", userID)
	}
	chart.User = *chain[0].focus
	chart.Peers = excluding(chain[0].peers, userID)
	for _, level := range chain[1:] {
		manager := *level.focus
		if opts.AllPeers {
			manager.Peers = excluding(level.peers, manager.ID)
		}
		chart.ManagerChain = append(chart.ManagerChain, manager)
	}

	if opts.Resolve {
		byID, err := ResolveByID(ctx, client, chart.userIDs(), opts.ResolveOptions)
		if err != nil {
			return OrgChart{}, err
		}
		chart.name(byID)
	}
	return chart, nil
}

func (c *OrgChart) people() []*OrgPerson {
	out := []*OrgPerson{&c.User}
	for i := range c.ManagerChain {
		out = append(out, &c.ManagerChain[i])
		for j := range c.ManagerChain[i].Peers {
			out = append(out, &c.ManagerChain[i].Peers[j])
		}
	}
	for i := range c.Peers {
		out = append(out, &c.Peers[i])
	}
	for i := range c.DirectReports {
		out = append(out, &c.DirectReports[i])
	}
	return out
}

func (c *OrgChart) userIDs() []string {
	var ids []string
	for _, p := range c.people() {
		ids = append(ids, p.ID)
	}
	return ids
}

// name fills in the names and titles of the people found in byID.
func (c *OrgChart) name(byID map[string]CompactUser) {
	for _, p := range c.people() {
		if u, ok := byID[p.ID]; ok {
			p.RealName = Label(u)
			p.Title = u.Title
		}
	}
}

func toOrgPerson(raw map[string]any) (OrgPerson, bool) {
	id := jsonx.Str(raw["user_id"])
	if id == "" {
		return OrgPerson{}, false
	}
	n, _ := jsonx.Int64(raw["report_count"])
	return OrgPerson{ID: id, ReportCount: int(n)}, true
}

func excluding(people []OrgPerson, id string) []OrgPerson {
	var out []OrgPerson
	for _, p := range people {
		if p.ID != id {
			out = append(out, p)
		}
	}
	return out
}
