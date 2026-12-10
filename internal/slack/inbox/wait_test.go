package inbox

import (
	"context"
	"testing"
	"time"

	"github.com/maelvls/slackcli/internal/slackapi"
)

// A message event without channel_type in a C… conversation is not taken
// for a channel message: group DMs made since 2021 have C IDs too.
func TestWaiterKind(t *testing.T) {
	infos := map[string]map[string]any{
		"C0MPIM0001": {"id": "C0MPIM0001", "is_mpim": true},
		"C0CHAN0001": {"id": "C0CHAN0001", "name": "general", "is_channel": true},
		"G0MPIM0001": {"id": "G0MPIM0001", "is_mpim": true},
	}
	refusals := map[string]string{
		"C0GONE0001": "channel_not_found",
		"C0SCOP0001": "missing_scope",
		"C0TOKN0001": "not_allowed_token_type",
	}
	lookups := map[string]int{}
	client := slackapi.NewFake(func(_ context.Context, method string, params map[string]any) (map[string]any, error) {
		switch method {
		case "users.counts":
			return map[string]any{"ok": true}, nil
		case "conversations.info":
		default:
			t.Fatalf("unexpected call %s", method)
		}
		id := params["channel"].(string)
		lookups[id]++
		if code := refusals[id]; code != "" {
			return map[string]any{"ok": false, "error": code}, nil
		}
		return map[string]any{"ok": true, "channel": infos[id]}, nil
	})
	w := &Waiter{f: &fetcher{client: client}, kinds: map[string]string{}, names: map[string]string{}}

	tests := []struct {
		channel, channelType, want string
		wantLookups                int
	}{
		{channel: "C0MPIM0001", want: KindMPIM, wantLookups: 1},
		{channel: "C0MPIM0001", want: KindMPIM, wantLookups: 1}, // cached
		{channel: "C0CHAN0001", want: convChannel, wantLookups: 1},
		{channel: "G0MPIM0001", want: KindMPIM, wantLookups: 1},
		{channel: "D0DM000001", want: KindDM},
		{channel: "C0OTHER001", channelType: "mpim", want: KindMPIM},
		// Cannot be looked at: taken for a channel, and not asked again.
		{channel: "C0GONE0001", want: convChannel, wantLookups: 1},
		{channel: "C0GONE0001", want: convChannel, wantLookups: 1},
		// Not allowed to look, for good: the same.
		{channel: "C0SCOP0001", want: convChannel, wantLookups: 1},
		{channel: "C0TOKN0001", want: convChannel, wantLookups: 1},
	}
	for _, tt := range tests {
		raw := map[string]any{}
		if tt.channelType != "" {
			raw["channel_type"] = tt.channelType
		}
		got, err := w.kind(context.Background(), tt.channel, raw)
		if err != nil {
			t.Fatalf("kind(%s): %v", tt.channel, err)
		}
		if got != tt.want {
			t.Errorf("kind(%s, channel_type %q) = %q, want %q", tt.channel, tt.channelType, got, tt.want)
		}
		if lookups[tt.channel] != tt.wantLookups {
			t.Errorf("%s looked up %d times, want %d", tt.channel, lookups[tt.channel], tt.wantLookups)
		}
	}
	if w.names["C0CHAN0001"] != "general" {
		t.Errorf("name of C0CHAN0001 = %q, want general", w.names["C0CHAN0001"])
	}

	// A reconnection asks again about what could not be looked up, and
	// only that.
	w.Reconnected()
	for _, id := range []string{"C0GONE0001", "C0MPIM0001"} {
		if _, err := w.kind(context.Background(), id, map[string]any{}); err != nil {
			t.Fatal(err)
		}
	}
	if lookups["C0GONE0001"] != 2 || lookups["C0MPIM0001"] != 1 {
		t.Errorf("after Reconnected, lookups = %v, want C0GONE0001 again and C0MPIM0001 not", lookups)
	}
}

// The conversations users.counts lists at the start cost no lookup when
// they post; a failing users.counts only means more lookups.
func TestWaiterLoadKinds(t *testing.T) {
	var info []string
	countsErr := false
	client := slackapi.NewFake(func(_ context.Context, method string, params map[string]any) (map[string]any, error) {
		switch method {
		case "users.counts":
			if countsErr {
				return map[string]any{"ok": false, "error": "not_allowed_token_type"}, nil
			}
			return map[string]any{"ok": true,
				"channels": []any{map[string]any{"id": "C0CHAN0001"}},
				"groups":   []any{map[string]any{"id": "C0MPIM0001", "is_mpim": true}, map[string]any{"id": "G0PRIV0001"}},
			}, nil
		case "conversations.info":
			id := params["channel"].(string)
			info = append(info, id)
			return map[string]any{"ok": true, "channel": map[string]any{"id": id, "is_mpim": id == "C0MPIM0001"}}, nil
		}
		t.Fatalf("unexpected call %s", method)
		return nil, nil
	})

	newWaiter := func() *Waiter {
		w := &Waiter{f: &fetcher{client: client}, kinds: map[string]string{}, names: map[string]string{}}
		if err := w.loadKinds(context.Background()); err != nil {
			t.Fatal(err)
		}
		return w
	}
	want := map[string]string{"C0CHAN0001": convChannel, "C0MPIM0001": KindMPIM, "G0PRIV0001": convChannel}

	w := newWaiter()
	for id, kind := range want {
		if got, err := w.kind(context.Background(), id, map[string]any{}); err != nil || got != kind {
			t.Errorf("kind(%s) = %q, %v, want %q", id, got, err, kind)
		}
	}
	if len(info) != 0 {
		t.Errorf("looked up %v, want none", info)
	}

	countsErr = true
	w = newWaiter()
	if got, _ := w.kind(context.Background(), "C0MPIM0001", map[string]any{}); got != KindMPIM {
		t.Errorf("kind(C0MPIM0001) without users.counts = %q, want %q", got, KindMPIM)
	}
	if len(info) != 1 {
		t.Errorf("looked up %v, want C0MPIM0001 once", info)
	}
}

// Dead credentials, a rate limit and a Slack failure are not a refusal:
// kind returns them (to re-import the credentials, or to catch up later)
// and guesses nothing.
func TestWaiterKindErrors(t *testing.T) {
	for _, code := range []string{"invalid_auth", "ratelimited", "internal_error"} {
		t.Run(code, func(t *testing.T) {
			client := slackapi.NewFake(func(context.Context, string, map[string]any) (map[string]any, error) {
				return map[string]any{"ok": false, "error": code}, nil
			})
			w := &Waiter{f: &fetcher{client: client}, kinds: map[string]string{}, names: map[string]string{}}
			if _, err := w.kind(context.Background(), "C0CHAN0001", map[string]any{}); err == nil {
				t.Errorf("kind = nil error, want %s", code)
			}
			if _, cached := w.kinds["C0CHAN0001"]; cached {
				t.Errorf("kind cached after %s", code)
			}
		})
	}
}

// A refused lookup is a guess for guessTTL; a rate-limited one is not
// tried again for failTTL, the error being returned meanwhile.
func TestWaiterKindTTLs(t *testing.T) {
	answers := map[string]map[string]any{
		"C0NEWM0001": {"ok": false, "error": "channel_not_found"},
		"C0BUSY0001": {"ok": false, "error": "ratelimited"},
	}
	lookups := map[string]int{}
	client := slackapi.NewFake(func(_ context.Context, _ string, params map[string]any) (map[string]any, error) {
		id := params["channel"].(string)
		lookups[id]++
		return answers[id], nil
	})
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	w := &Waiter{f: &fetcher{client: client}, kinds: map[string]string{}, names: map[string]string{}, now: func() time.Time { return now }}
	kind := func(id string) (string, error) { return w.kind(context.Background(), id, map[string]any{}) }

	if got, err := kind("C0NEWM0001"); err != nil || got != convChannel {
		t.Fatalf("kind(C0NEWM0001) = %q, %v, want a channel guess", got, err)
	}
	if _, err := kind("C0BUSY0001"); !slackapi.IsTransient(err) {
		t.Fatalf("kind(C0BUSY0001) error = %v, want a transient one", err)
	}

	now = now.Add(failTTL / 2)
	kind("C0NEWM0001")
	if _, err := kind("C0BUSY0001"); !slackapi.IsTransient(err) {
		t.Errorf("kind(C0BUSY0001) within failTTL: error = %v, want the transient one again", err)
	}
	if lookups["C0NEWM0001"] != 1 || lookups["C0BUSY0001"] != 1 {
		t.Errorf("within failTTL, lookups = %v, want one each", lookups)
	}

	now = now.Add(failTTL)
	kind("C0BUSY0001")
	if lookups["C0BUSY0001"] != 2 {
		t.Errorf("after failTTL, C0BUSY0001 looked up %d times, want 2", lookups["C0BUSY0001"])
	}

	// The group DM can be described now.
	answers["C0NEWM0001"] = map[string]any{"ok": true, "channel": map[string]any{"id": "C0NEWM0001", "is_mpim": true}}
	now = now.Add(guessTTL)
	if got, _ := kind("C0NEWM0001"); got != KindMPIM {
		t.Errorf("kind(C0NEWM0001) after guessTTL = %q, want %q", got, KindMPIM)
	}
}

// users.counts is read at the first lookup, not when the Waiter is made;
// after a failure it is read again countsRetry later, and after a
// reconnection, which picks up a group DM made a private channel.
func TestWaiterCountsLazy(t *testing.T) {
	var calls []string
	countsAnswer := map[string]any{"ok": false, "error": "ratelimited"}
	client := slackapi.NewFake(func(_ context.Context, method string, params map[string]any) (map[string]any, error) {
		calls = append(calls, method)
		if method == "users.counts" {
			return countsAnswer, nil
		}
		id := params["channel"].(string)
		return map[string]any{"ok": true, "channel": map[string]any{"id": id}}, nil
	})
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	w := &Waiter{f: &fetcher{client: client}, kinds: map[string]string{}, names: map[string]string{}, countsDue: true, now: func() time.Time { return now }}
	kind := func(id string) string {
		got, err := w.kind(context.Background(), id, map[string]any{})
		if err != nil {
			t.Fatalf("kind(%s): %v", id, err)
		}
		return got
	}
	count := func(method string) int {
		n := 0
		for _, c := range calls {
			if c == method {
				n++
			}
		}
		return n
	}

	kind("D0DM000001")
	if len(calls) != 0 {
		t.Errorf("calls for a DM = %v, want none", calls)
	}
	kind("C0CHAN0001") // users.counts fails: looked up
	now = now.Add(countsRetry / 2)
	kind("C0CHAN0002")
	if count("users.counts") != 1 || count("conversations.info") != 2 {
		t.Errorf("before countsRetry, calls = %v, want users.counts once and two lookups", calls)
	}

	countsAnswer = map[string]any{"ok": true, "groups": []any{map[string]any{"id": "C0CONV0001", "is_mpim": true}}}
	now = now.Add(countsRetry)
	if got := kind("C0CONV0001"); got != KindMPIM || count("users.counts") != 2 {
		t.Errorf("after countsRetry, kind = %q with calls %v, want %q from a second users.counts", got, calls, KindMPIM)
	}
	kind("C0CONV0001")
	if count("users.counts") != 2 {
		t.Errorf("users.counts read %d times once loaded, want 2", count("users.counts"))
	}

	// Made a private channel while the stream was down.
	countsAnswer = map[string]any{"ok": true, "groups": []any{map[string]any{"id": "C0CONV0001"}}}
	w.Reconnected()
	if got := kind("C0CONV0001"); got != convChannel || count("users.counts") != 3 {
		t.Errorf("after Reconnected, kind = %q with calls %v, want a channel from a third users.counts", got, calls)
	}
}
