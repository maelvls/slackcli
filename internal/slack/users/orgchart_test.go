package users

import (
	"reflect"
	"strings"
	"testing"
)

func orgP(id string, reports int) map[string]any {
	return map[string]any{"user_id": id, "report_count": reports}
}

// orgChartResponse is what users.profile.relationships.getOrgChart answers
// for UALICE0001, who has one report (UBOB000001) and one peer
// (UCAROL0001), reports to UDAVE00001 (who has a peer, UERIN00001), who
// reports to UTOP000001.
func orgChartResponse() map[string]any {
	return map[string]any{"ok": true, "levels": []any{
		map[string]any{"focus": nil, "peers": []any{orgP("UBOB000001", 0)}},
		map[string]any{"focus": orgP("UALICE0001", 1), "peers": []any{orgP("UALICE0001", 1), orgP("UCAROL0001", 3)}},
		map[string]any{"focus": orgP("UDAVE00001", 2), "peers": []any{orgP("UDAVE00001", 2), orgP("UERIN00001", 7)}},
		map[string]any{"focus": orgP("UTOP000001", 2), "peers": []any{}},
	}}
}

func orgRecorder(t *testing.T, chart map[string]any) *recorder {
	t.Helper()
	return &recorder{serve: func(method string, params map[string]any) (map[string]any, error) {
		switch method {
		case "users.profile.relationships.getOrgChart":
			return chart, nil
		case "users.info":
			id := params["user"].(string)
			return map[string]any{"ok": true, "user": map[string]any{
				"id": id, "real_name": "Name " + id, "profile": map[string]any{"title": "Title " + id},
			}}, nil
		}
		t.Fatalf("unexpected call %s", method)
		return nil, nil
	}}
}

func TestFetchOrgChart(t *testing.T) {
	r := orgRecorder(t, orgChartResponse())
	got, err := FetchOrgChart(t.Context(), r.client(), "UALICE0001", OrgChartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := OrgChart{
		User:          OrgPerson{ID: "UALICE0001", ReportCount: 1},
		ManagerChain:  []OrgPerson{{ID: "UDAVE00001", ReportCount: 2}, {ID: "UTOP000001", ReportCount: 2}},
		Peers:         []OrgPerson{{ID: "UCAROL0001", ReportCount: 3}},
		DirectReports: []OrgPerson{{ID: "UBOB000001"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if m := r.methods(); !reflect.DeepEqual(m, []string{"users.profile.relationships.getOrgChart"}) {
		t.Errorf("calls = %v", m)
	}
	if p := r.calls[0].params; !reflect.DeepEqual(p, map[string]any{"user": "UALICE0001"}) {
		t.Errorf("params = %v", p)
	}
}

func TestFetchOrgChartAllPeersAndNames(t *testing.T) {
	r := orgRecorder(t, orgChartResponse())
	got, err := FetchOrgChart(t.Context(), r.client(), "UALICE0001", OrgChartOptions{
		AllPeers: true, Resolve: true, ResolveOptions: ResolveOptions{CacheDir: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	named := func(id string, reports int) OrgPerson {
		return OrgPerson{ID: id, RealName: "Name " + id, Title: "Title " + id, ReportCount: reports}
	}
	dave := named("UDAVE00001", 2)
	dave.Peers = []OrgPerson{named("UERIN00001", 7)}
	want := OrgChart{
		User:          named("UALICE0001", 1),
		ManagerChain:  []OrgPerson{dave, named("UTOP000001", 2)},
		Peers:         []OrgPerson{named("UCAROL0001", 3)},
		DirectReports: []OrgPerson{named("UBOB000001", 0)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestFetchOrgChartNoReportsNoManager(t *testing.T) {
	// A member Slack knows no manager for (a bot, the top of the org):
	// a single level, focused on the member.
	r := orgRecorder(t, map[string]any{"ok": true, "levels": []any{
		map[string]any{"focus": orgP("UBOT000001", 0), "peers": []any{orgP("UBOT000001", 0)}},
	}})
	got, err := FetchOrgChart(t.Context(), r.client(), "UBOT000001", OrgChartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := OrgChart{User: OrgPerson{ID: "UBOT000001"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestFetchOrgChartMissing(t *testing.T) {
	r := orgRecorder(t, map[string]any{"ok": true, "levels": []any{}})
	if _, err := FetchOrgChart(t.Context(), r.client(), "UALICE0001", OrgChartOptions{}); err == nil {
		t.Fatal("want an error when the answer has no level for the user")
	}
}

func TestFetchOrgChartStopsAtALevelWithoutFocus(t *testing.T) {
	// A level of the chain without a focus (a manager Slack does not
	// name): the manager above it must not be printed as the manager.
	r := orgRecorder(t, map[string]any{"ok": true, "levels": []any{
		map[string]any{"focus": orgP("UALICE0001", 0), "peers": []any{orgP("UALICE0001", 0)}},
		map[string]any{"focus": nil, "peers": []any{}},
		map[string]any{"focus": orgP("UTOP000001", 1), "peers": []any{}},
	}})
	got, err := FetchOrgChart(t.Context(), r.client(), "UALICE0001", OrgChartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ManagerChain) != 0 {
		t.Errorf("manager chain = %+v, want none", got.ManagerChain)
	}
}

func TestFetchOrgChartStandardTokenSaysBrowserCredentials(t *testing.T) {
	r := &recorder{serve: func(string, map[string]any) (map[string]any, error) {
		return map[string]any{"ok": false, "error": "not_allowed_token_type"}, nil
	}}
	_, err := FetchOrgChart(t.Context(), r.userTokenClient(), "UALICE0001", OrgChartOptions{})
	if err == nil || !strings.Contains(err.Error(), "browser session credentials") || !strings.Contains(err.Error(), "auth import-desktop") {
		t.Errorf("err = %v, want one that asks for browser credentials", err)
	}
	if m := r.methods(); len(m) != 0 {
		t.Errorf("calls = %v, want none: the token is refused before calling Slack", m)
	}
}
