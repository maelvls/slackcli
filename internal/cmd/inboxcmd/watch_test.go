package inboxcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maelvls/slackcli/internal/authextract"
	"github.com/maelvls/slackcli/internal/clictx"
	"github.com/maelvls/slackcli/internal/slack/inbox"
	"github.com/maelvls/slackcli/internal/slack/messages"
)

// syncBuffer is a bytes.Buffer that the test reads while the command
// writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) lines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Split(strings.TrimSuffix(s.b.String(), "\n"), "\n")
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// runWatch runs "inbox watch" for d, then interrupts it, and returns the
// lines it printed.
func (h *harness) runWatch(t *testing.T, d time.Duration, args ...string) []map[string]any {
	t.Helper()
	saveEvery, coverMargin = 10*time.Millisecond, 0
	t.Cleanup(func() { saveEvery, coverMargin = time.Minute, time.Minute })
	out := &syncBuffer{}
	h.rt.Stdout = out
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	cmd := New(h.rt)
	cmd.SetArgs(append([]string{"watch"}, args...))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.ExecuteContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("inbox watch %v: %v, want it to run until interrupted", args, err)
	}
	if out.String() == "" {
		return nil
	}
	var items []map[string]any
	for _, line := range out.lines() {
		var item map[string]any
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			t.Fatalf("not one JSON object per line: %q", out.String())
		}
		items = append(items, item)
	}
	return items
}

// serveDM answers the catch-up search with a DM from alice whose newest
// message is *newest (read at each call).
func serveDM(mu *sync.Mutex, newest *string) func(method string, params map[string]any) map[string]any {
	return func(method string, params map[string]any) map[string]any {
		mu.Lock()
		ts := *newest
		mu.Unlock()
		switch method {
		case "search.messages":
			var matches []any
			if strings.HasPrefix(params["query"].(string), "to:") {
				matches = append(matches, map[string]any{
					"channel": map[string]any{"id": "D000000001", "is_im": true, "name": "U000000009"},
					"user":    "U000000009", "ts": ts,
					"permalink": "https://acme.slack.com/archives/D000000001/p" + strings.ReplaceAll(ts, ".", ""),
				})
			}
			return map[string]any{"messages": map[string]any{"matches": matches, "paging": map[string]any{"pages": 1.0}}}
		case "conversations.history":
			if params["channel"] == "D000000001" {
				return map[string]any{"messages": []any{map[string]any{"ts": ts, "user": "U000000009", "text": "ping " + strings.Repeat("long ", 100)}}}
			}
			return map[string]any{"messages": []any{}}
		}
		return nil
	}
}

// What came while no watcher ran is printed once (there are two catch-ups
// at start), then what the stream brings; each line is one compact item.
func TestWatchCatchUpThenStream(t *testing.T) {
	dmTS, mention := tsAgo(time.Hour), tsAgo(-time.Minute)
	var mu sync.Mutex
	events := []string{
		// Noise: a channel message without mention, a bot writing in its
		// DM with me (as an app does: user and bot_id), my own message.
		event(`"channel":"C000000001","channel_type":"channel","user":"U000000009","text":"hi all","ts":"` + tsAgo(-10*time.Second) + `"`),
		event(`"channel":"D000000007","channel_type":"im","user":"U000000005","bot_id":"B000000005","text":"question for you","ts":"` + tsAgo(-11*time.Second) + `"`),
		event(`"channel":"D000000001","user":"U000000001","text":"me","ts":"` + tsAgo(-12*time.Second) + `","thread_ts":"` + tsAgo(-12*time.Second) + `"`),
		event(`"channel":"C000000002","channel_type":"channel","user":"U000000008","text":"<@U000000001> look","ts":"` + mention + `"`),
	}
	serve := serveDM(&mu, &dmTS)
	h := waitHarness(t, events, func(method string, params map[string]any) map[string]any {
		if method == "conversations.replies" && params["ts"] == mention {
			return map[string]any{"messages": []any{map[string]any{"ts": mention, "user": "U000000008", "text": "<@U000000001> look"}}}
		}
		return serve(method, params)
	})
	items := h.runWatch(t, 500*time.Millisecond, "--since", "3h", "--no-state")
	if len(items) != 2 {
		t.Fatalf("printed %d lines, want 2: %v", len(items), items)
	}
	byKind := map[string]map[string]any{}
	for _, it := range items {
		byKind[it["kind"].(string)] = it
	}
	dm, m := byKind["dm"], byKind["mention"]
	if dm == nil || dm["ts"] != dmTS || dm["permalink"] == nil || m == nil || m["ts"] != mention {
		t.Fatalf("items = %v", items)
	}
	if text := dm["text"].(string); len([]rune(text)) > defaultWatchBodyChars+5 {
		t.Errorf("text not cut to %d characters: %d", defaultWatchBodyChars, len([]rune(text)))
	}
}

// A watcher restarted with the same command prints neither what the
// previous run printed nor what came before its cursor, but prints an item
// again when a newer message lands there.
func TestWatchResumesWithoutDuplicates(t *testing.T) {
	dmTS := tsAgo(time.Hour)
	var mu sync.Mutex
	h := waitHarness(t, nil, serveDM(&mu, &dmTS))
	start := tsAgo(2 * time.Hour)

	if items := h.runWatch(t, 300*time.Millisecond, "--since", start, "--state", "test"); len(items) != 1 || items[0]["ts"] != dmTS {
		t.Fatalf("first run printed %v", items)
	}
	path := watchStatePath("test", "https://acme.slack.com/")
	st, err := loadWatchState(path)
	if err != nil {
		t.Fatal(err)
	}
	// The stream was live: the cursor followed the clock.
	if messages.CompareTS(st.After, dmTS) <= 0 {
		t.Errorf("cursor = %s, want after %s", st.After, dmTS)
	}

	// The same item, with the cursor put back before it (as a --since
	// would): the printed list keeps it from coming again.
	st.After = start
	st.Printed = map[string]string{"D000000001:": dmTS}
	data, _ := json.Marshal(st)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if items := h.runWatch(t, 300*time.Millisecond, "--state", "test"); len(items) != 0 {
		t.Fatalf("second run printed again: %v", items)
	}

	// A newer message in the same DM: a new item.
	mu.Lock()
	dmTS = tsAgo(30 * time.Minute)
	mu.Unlock()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if items := h.runWatch(t, 300*time.Millisecond, "--state", "test"); len(items) != 1 || items[0]["ts"] != dmTS {
		t.Fatalf("third run printed %v", items)
	}

	// Another --state is another watcher: it prints the item too.
	if items := h.runWatch(t, 300*time.Millisecond, "--since", start, "--state", "other"); len(items) != 1 {
		t.Fatalf("another state printed %v", items)
	}
}

// A truncated catch-up does not move the cursor: the next run looks again
// at what it left out.
func TestWatchTruncatedCatchUpKeepsCursor(t *testing.T) {
	dm1, dm2 := tsAgo(time.Hour), tsAgo(50*time.Minute)
	h := waitHarness(t, nil, func(method string, params map[string]any) map[string]any {
		switch method {
		case "search.messages":
			var matches []any
			if strings.HasPrefix(params["query"].(string), "to:") {
				for i, ts := range []string{dm1, dm2} {
					id := fmt.Sprintf("D00000000%d", i+1)
					matches = append(matches, map[string]any{
						"channel": map[string]any{"id": id, "is_im": true, "name": "U000000009"},
						"user":    "U000000009", "ts": ts,
						"permalink": "https://acme.slack.com/archives/" + id + "/p" + strings.ReplaceAll(ts, ".", ""),
					})
				}
			}
			return map[string]any{"messages": map[string]any{"matches": matches, "paging": map[string]any{"pages": 1.0}}}
		case "conversations.history":
			ts := dm1
			if params["channel"] == "D000000002" {
				ts = dm2
			}
			return map[string]any{"messages": []any{map[string]any{"ts": ts, "user": "U000000009", "text": "ping"}}}
		}
		return nil
	})
	start := tsAgo(2 * time.Hour)
	if items := h.runWatch(t, 300*time.Millisecond, "--since", start, "--state", "trunc", "--max-conversations", "1"); len(items) != 1 {
		t.Fatalf("printed %v", items)
	}
	st, err := loadWatchState(watchStatePath("trunc", "https://acme.slack.com/"))
	if err != nil {
		t.Fatal(err)
	}
	if st.After != start {
		t.Errorf("cursor = %s, want it left at %s", st.After, start)
	}
}

// Credentials that Slack rejects at the start are refreshed from Slack
// Desktop, and the watcher carries on from the same cursor.
func TestWatchRefreshesCredentials(t *testing.T) {
	dmTS := tsAgo(time.Hour)
	var mu sync.Mutex
	var rejected atomic.Bool
	serve := serveDM(&mu, &dmTS)
	h := waitHarness(t, nil, func(method string, params map[string]any) map[string]any {
		if method == "auth.test" && rejected.CompareAndSwap(false, true) {
			return map[string]any{"ok": false, "error": "invalid_auth"}
		}
		return serve(method, params)
	})
	h.rt.Desktop = func(context.Context) (*authextract.Extracted, error) {
		return &authextract.Extracted{
			CookieD: "xoxd-fresh",
			Teams:   []authextract.Team{{URL: "https://acme.slack.com/", Token: "xoxc-fresh"}},
		}, nil
	}
	if items := h.runWatch(t, 500*time.Millisecond, "--since", "3h", "--no-state"); len(items) != 1 || items[0]["ts"] != dmTS {
		t.Fatalf("printed %v", items)
	}
}

// A burst of messages that cannot be judged (Slack rate limits the reads)
// is looked for by one catch-up, not one per message: each costs three
// searches.
func TestWatchCoalescesMissedCatchUps(t *testing.T) {
	var events []string
	for i := range 6 {
		events = append(events, event(`"channel":"C000000002","channel_type":"channel","user":"U000000008","text":"<@U000000001> look","ts":"`+tsAgo(-time.Duration(i+1)*time.Second)+`"`))
	}
	h := waitHarness(t, events, func(method string, params map[string]any) map[string]any {
		if method == "conversations.replies" {
			return map[string]any{"ok": false, "error": "ratelimited"}
		}
		return nil
	})
	h.runWatch(t, 300*time.Millisecond, "--no-state")
	// Two catch-ups at the connection, and those for the burst: one, maybe
	// twice when a message came too late for its first search.
	if n := h.count("search.messages"); n > 3*4 {
		t.Errorf("search.messages called %d times for a burst of %d messages: %v", n, len(events), h.methods)
	}
}

func TestWatchExcludeChannel(t *testing.T) {
	dmTS := tsAgo(time.Hour)
	var mu sync.Mutex
	h := waitHarness(t, nil, serveDM(&mu, &dmTS))
	if items := h.runWatch(t, 300*time.Millisecond, "--since", "3h", "--no-state", "--exclude-channel", "D000000001"); len(items) != 0 {
		t.Fatalf("printed %v", items)
	}
}

func TestWatchRejectsBadFlags(t *testing.T) {
	h := newHarness(t, serveInbox(tsAgo(time.Hour)))
	for _, args := range [][]string{
		{"watch", "--state", "x", "--no-state"},
		{"watch", "--state", "../x"},
		{"watch", "--since", "yesterday"},
		{"watch", "--max-conversations", "0"},
	} {
		if err := h.run(args...); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

func TestPrinterEmit(t *testing.T) {
	out := &syncBuffer{}
	p := &printer{rt: &clictx.Context{Stdout: out}, printed: map[string]string{"C1:1.000001": "5.000000"}, after: "1.000000"}
	items := []inbox.Item{
		{Kind: inbox.KindThread, ChannelID: "C1", ThreadTS: "1.000001", TS: "5.000000"}, // printed already
		{Kind: inbox.KindDM, ChannelID: "D1", TS: "7.000000", Text: "line one\nline two"},
		{Kind: inbox.KindMention, ChannelID: "C2", ThreadTS: "6.000000", TS: "6.000000"},
	}
	if err := p.emit(items); err != nil {
		t.Fatal(err)
	}
	lines := out.lines()
	// Oldest first, one line each, the newline of the text escaped.
	if len(lines) != 2 || !strings.Contains(lines[0], `"C2"`) || !strings.Contains(lines[1], `line one\nline two`) {
		t.Fatalf("printed %q", lines)
	}
	if err := p.emit(items); err != nil {
		t.Fatal(err)
	}
	if n := len(out.lines()); n != 2 {
		t.Errorf("printed again: %d lines", n)
	}
	// A newer message in the thread printed before: printed.
	if err := p.emit([]inbox.Item{{Kind: inbox.KindThread, ChannelID: "C1", ThreadTS: "1.000001", TS: "8.000000"}}); err != nil {
		t.Fatal(err)
	}
	if n := len(out.lines()); n != 3 {
		t.Errorf("newer message not printed: %d lines", n)
	}
}

// The state file keeps only what the next run can find again: the items
// newer than the cursor.
func TestPrinterSavePrunes(t *testing.T) {
	path := t.TempDir() + "/state.json"
	p := &printer{rt: &clictx.Context{Stdout: io.Discard}, path: path, after: "1770000001.000000",
		printed: map[string]string{"D1:": "1770000002.000000", "D2:": "1770000004.000000"}}
	p.advance("1770000003.000000")
	p.advance("1770000002.500000") // never back
	st, err := loadWatchState(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.After != "1770000003.000000" || len(st.Printed) != 1 || st.Printed["D2:"] != "1770000004.000000" {
		t.Errorf("state = %+v", st)
	}
}

// A cursor older than maxResume is brought forward; a saved cursor wins
// over --since, so that the same command re-armed does not look back again.
func TestNewPrinterCursor(t *testing.T) {
	newHarness(t, serveInbox(tsAgo(time.Hour)))
	rt := &clictx.Context{Stdout: io.Discard, Stderr: io.Discard}
	ws := "https://acme.slack.com/"
	path := watchStatePath("old", ws)
	p := &printer{rt: rt, path: path, after: tsAgo(10 * 24 * time.Hour), printed: map[string]string{}}
	p.advance(p.after)

	got, err := newPrinter(rt, watchArgs{state: "old"}, ws)
	if err != nil {
		t.Fatal(err)
	}
	if messages.CompareTS(got.after, tsAgo(maxResume+time.Minute)) < 0 || messages.CompareTS(got.after, tsAgo(maxResume-time.Minute)) > 0 {
		t.Errorf("after = %s, want about 3 days ago", got.after)
	}
	since := tsAgo(5 * 24 * time.Hour)
	if got, _ := newPrinter(rt, watchArgs{state: "old", since: since}, ws); got.after == since {
		t.Errorf("after = %s: --since won over the saved cursor", got.after)
	}
	if got, _ := newPrinter(rt, watchArgs{state: "new", since: since}, ws); got.after != since {
		t.Errorf("after = %s, want --since %s without a saved cursor", got.after, since)
	}
	// No state, no --since: now.
	if got, _ := newPrinter(rt, watchArgs{}, ws); messages.CompareTS(got.after, tsAgo(time.Minute)) < 0 {
		t.Errorf("after = %s, want now", got.after)
	}
}

// The starting cursor is saved before any connection, and a state file
// that cannot be written is told on stderr, once.
func TestPrinterSaveAtStartAndFailure(t *testing.T) {
	var stderr syncBuffer
	dir := t.TempDir()
	p := &printer{rt: &clictx.Context{Stdout: io.Discard, Stderr: &stderr}, path: dir + "/state.json", printed: map[string]string{}, after: "1770000001.000000"}
	p.advance(p.after)
	if st, err := loadWatchState(p.path); err != nil || st.After != "1770000001.000000" {
		t.Fatalf("state = %+v, %v", st, err)
	}
	p.path = dir + "/state.json/not-a-dir/state.json"
	p.advance("1770000002.000000")
	p.advance("1770000003.000000")
	if n := strings.Count(stderr.String(), "cannot save the state file"); n != 1 {
		t.Errorf("warned %d times: %q", n, stderr.String())
	}
}
