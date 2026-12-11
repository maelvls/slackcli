package inboxcmd

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/maelvls/slackcli/internal/appinfo"
	"github.com/maelvls/slackcli/internal/cachefile"
	"github.com/maelvls/slackcli/internal/clictx"
	"github.com/maelvls/slackcli/internal/cmd/cmdutil"
	"github.com/maelvls/slackcli/internal/output"
	"github.com/maelvls/slackcli/internal/slack/channels"
	"github.com/maelvls/slackcli/internal/slack/inbox"
	"github.com/maelvls/slackcli/internal/slack/messages"
	"github.com/maelvls/slackcli/internal/slack/rtm"
	"github.com/maelvls/slackcli/internal/slackapi"
)

// Tests shorten these.
var (
	// saveEvery is how often the state file is written when nothing is
	// printed, so that the cursor follows the clock.
	saveEvery = time.Minute
	// coverMargin is how far behind the clock the saved cursor stays
	// while the stream is live: a message being judged when the process
	// is stopped is looked at again by the next run.
	coverMargin = time.Minute
)

const (
	// defaultWatchBodyChars keeps a line short enough for a notification.
	defaultWatchBodyChars = 200
	// defaultStateName is the state used without --state.
	defaultStateName = "default"
	// maxResume is how far back a run resumes from a state file: an older
	// cursor (a watcher that did not run for a week) is brought forward,
	// as "inbox" looks back 3 days by default.
	maxResume = 3 * 24 * time.Hour
)

var stateNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// watchState is what the state file holds between two runs.
type watchState struct {
	// After is the cursor: everything up to it was looked at. The next run
	// looks for what came after it.
	After string `json:"after"`
	// Printed holds, by "channel:thread_ts", the ts of the newest message
	// printed for that item, for the items newer than After: the next
	// run finds them again and must not print them twice.
	Printed map[string]string `json:"printed,omitempty"`
}

func newWatch(rt *clictx.Context) *cobra.Command {
	var (
		workspace, since, state string
		noState, noThreads      bool
		maxBodyChars            int
		maxConversations        int
		exclude                 []string
	)
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Stream the new inbox items, one JSON line each, without ever exiting",
		Long: `Stay connected to Slack and print one compact JSON line for each new item
of the inbox (an unanswered DM or group DM, an @mention, a reply in a
thread you posted in: see "inbox"), as it arrives. It never exits on its
own: it is made to run under an agent's Monitor, where each line is one
notification. Nothing else goes to stdout; notes, reconnections and
transient errors go to stderr.

Each line is an item as in "inbox" (kind, channel_id, channel_name,
thread_ts, ts, first_ts, count, author, text, permalink), its text cut to
--max-body-chars. An item comes again when a newer message from someone
else lands in the same conversation or thread; "count" and "first_ts"
only cover the messages since the run started from its cursor.

It judges each message as it arrives, like "inbox wait": a channel message
that neither mentions you nor replies in a thread you posted in costs no
call. At start, after each reconnection, and when a message could not be
judged, Slack's search looks for what came while nothing listened, from
the cursor on.

Resuming: by default the cursor and the items already printed are kept
in a state file (in the cache directory, one per --state name and
workspace), so that a watcher restarted with the same command, such as a
Monitor re-armed after its timeout, prints what came in between and
nothing it printed already. Agents that watch at the same time must each
use their own --state name: an item printed for one is not printed for
another with the same state. A cursor older than 3 days is brought
forward to 3 days ago. Without a state file (the first run, or
--no-state), it starts at --since, by default now; --since also overrides
the cursor of the state file (what was printed is still not printed
again).

Transient failures (the network, the VPN, a rate limit, Slack failing)
are noted on stderr and tried again, with growing pauses; nothing is sent
to Slack while the VPN is down (see SLACKCLI_REQUIRE_VPN). It exits, with
status 1, only on what waiting will not fix, such as credentials Slack
rejects even after a refresh, and with 130 when interrupted.

Like "inbox wait", it needs browser session credentials or a classic
token: not the token of a Slack app.`,
		Example: `  slackcli inbox watch
  slackcli inbox watch --state review --no-threads
  slackcli inbox watch --no-state --since 2h --exclude-channel D0123456789`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := cmdutil.CheckMaxChars("--max-body-chars", maxBodyChars); err != nil {
				return err
			}
			if err := checkMaxConversations(maxConversations); err != nil {
				return err
			}
			if noState && cmd.Flags().Changed("state") {
				return fmt.Errorf("--state and --no-state cannot be used together")
			}
			if !stateNameRe.MatchString(state) {
				return fmt.Errorf("invalid --state %q: use letters, digits, '.', '_' and '-' only", state)
			}
			start := ""
			if since != "" {
				var err error
				if start, err = parseWatchSince(since, now()); err != nil {
					return err
				}
			}
			stateName := state
			if noState {
				stateName = ""
			}
			return runWatch(cmd.Context(), rt, watchArgs{
				workspace: workspace, since: start, state: stateName, exclude: exclude,
				opts: inbox.Options{
					MaxBodyChars: maxBodyChars, MaxConversations: maxConversations, NoThreads: noThreads,
					Names: channels.NewNames(channels.NamesOptions{}),
				},
			})
		},
	}
	clictx.AddWorkspaceFlag(cmd, &workspace)
	cmd.Flags().StringVar(&state, "state", defaultStateName, "Name of the state file to resume from and save to; one per agent that watches")
	cmd.Flags().BoolVar(&noState, "no-state", false, "Neither resume from nor save a state file")
	cmd.Flags().StringVar(&since, "since", "", "Look from this point on: a Slack ts, a number of days or hours (3d, 12h), or a day (2026-01-31); by default, the cursor of the state file, else now")
	cmd.Flags().IntVar(&maxBodyChars, "max-body-chars", defaultWatchBodyChars, "Max text characters per line (-1 for unlimited)")
	cmd.Flags().IntVar(&maxConversations, "max-conversations", inbox.DefaultMaxConversations, "Max conversations and threads each catch-up search inspects")
	cmd.Flags().BoolVar(&noThreads, "no-threads", false, "Leave out the new replies in threads you posted in (kind thread)")
	cmd.Flags().StringSliceVar(&exclude, "exclude-channel", nil, "Never print the items of these conversation IDs (such as the DM another agent owns); repeat the flag or separate them with commas")
	return clictx.NoTimeout(cmd)
}

// parseWatchSince reads --since: a Slack ts, or what "inbox --since"
// takes.
func parseWatchSince(input string, at time.Time) (string, error) {
	if strings.Contains(input, ".") {
		return cmdutil.ParseTS("--since", input)
	}
	t, err := inbox.ParseSince(input, at)
	if err != nil {
		return "", err
	}
	return tsOf(t), nil
}

// tsOf formats t as a Slack timestamp.
func tsOf(t time.Time) string {
	micro := t.UnixMicro()
	return strconv.FormatInt(micro/1e6, 10) + "." + fmt.Sprintf("%06d", micro%1e6)
}

type watchArgs struct {
	workspace string
	// since is the cursor given by --since, "" for the state file's.
	since string
	// state is the name of the state file, "" for none.
	state   string
	exclude []string
	opts    inbox.Options
}

// watchStatePath is where the state called name of a workspace lives.
func watchStatePath(name, workspaceURL string) string {
	return cachefile.Path(appinfo.CacheDir(), "inbox-watch-"+name, workspaceURL)
}

func loadWatchState(path string) (watchState, error) {
	var st watchState
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return watchState{}, fmt.Errorf("%s: %w", path, err)
	}
	if st.After != "" {
		if _, err := cmdutil.ParseTS("after", st.After); err != nil {
			return watchState{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	return st, nil
}

// printer prints each item once, and keeps the state file.
type printer struct {
	rt      *clictx.Context
	exclude []string
	path    string

	mu sync.Mutex
	// printed is by "channel:thread_ts" the ts of the newest message
	// printed for that item, this run or the ones before.
	printed map[string]string
	// after is the cursor saved: everything before it was looked at.
	after string
}

func itemKey(it inbox.Item) string { return it.ChannelID + ":" + it.ThreadTS }

// emit prints the items not printed yet, oldest first, and saves the state
// when it printed any.
func (p *printer) emit(items []inbox.Item) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	items = slices.Clone(items)
	slices.SortFunc(items, func(a, b inbox.Item) int { return messages.CompareTS(a.TS, b.TS) })
	n := 0
	for _, it := range items {
		if slices.Contains(p.exclude, it.ChannelID) {
			continue
		}
		key := itemKey(it)
		if messages.CompareTS(it.TS, p.printed[key]) <= 0 {
			continue
		}
		line, err := output.MarshalCompact(it)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(p.rt.Stdout, "%s\n", line); err != nil {
			return err
		}
		p.printed[key] = it.TS
		n++
	}
	if n > 0 {
		p.saveLocked()
	}
	return nil
}

// advance moves the cursor to after, when later, and saves the state.
func (p *printer) advance(after string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if messages.CompareTS(after, p.after) > 0 {
		p.after = after
	}
	p.saveLocked()
}

// saveLocked writes the state file, with the items the next run can find
// again: those newer than the cursor.
func (p *printer) saveLocked() {
	if p.path == "" {
		return
	}
	st := watchState{After: p.after, Printed: map[string]string{}}
	for key, ts := range p.printed {
		if messages.CompareTS(ts, p.after) > 0 {
			st.Printed[key] = ts
		}
	}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	unlock := cachefile.Lock(p.path)
	defer unlock()
	cachefile.Write(p.path, data)
}

func runWatch(ctx context.Context, rt *clictx.Context, a watchArgs) error {
	// Read once, here: the goroutines below are not all waited for.
	clockStep, indexLag, retryDelay, saveEvery, coverMargin := clockStep, indexLag, retryDelay, saveEvery, coverMargin
	ws := rt.EffectiveWorkspace(a.workspace)

	var (
		p *printer
		// stopErr is the error, that waiting will not fix, which
		// ended the stream.
		stopErr error
		stopMu  sync.Mutex
	)
	stream, stopStream := context.WithCancel(ctx)
	defer stopStream()
	fail := func(err error) {
		stopMu.Lock()
		if stopErr == nil {
			stopErr = err
		}
		stopMu.Unlock()
		stopStream()
	}

	var (
		mu sync.Mutex
		// connected is whether the stream is up; lastHello is when it was
		// last (re)opened, and lastCatchUp when the last catch-up that
		// succeeded started. missedAt is when the oldest message that
		// could not be judged, and was not looked for since, came.
		connected                        bool
		lastHello, lastCatchUp, missedAt time.Time
	)
	// coveredUntil returns how far everything was looked at, "" when it
	// cannot say: the stream is up, the catch-up after its hello ran late
	// enough for Slack's search index, and no message waits to be
	// looked for again.
	coveredUntil := func() string {
		mu.Lock()
		defer mu.Unlock()
		if !connected || lastCatchUp.Before(lastHello.Add(indexLag)) || !missedAt.IsZero() {
			return ""
		}
		return tsOf(now().Add(-coverMargin))
	}

	// catchUps holds every goroutine that may print or save the state:
	// all of them end before the command does.
	var catchUps sync.WaitGroup
	defer catchUps.Wait()
	// catchUp looks for what the stream may have missed, after delay; a
	// transient failure is tried again later.
	catchUp := func(w *inbox.Waiter, delay time.Duration) {
		catchUps.Go(func() {
			for {
				if delay > 0 {
					t := time.NewTimer(delay)
					select {
					case <-stream.Done():
						t.Stop()
						return
					case <-t.C:
					}
				}
				start := now()
				res, err := w.CatchUp(stream)
				switch {
				case err == nil:
					if err := p.emit(res.Items); err != nil {
						fail(err)
						return
					}
					mu.Lock()
					if start.After(lastCatchUp) {
						lastCatchUp = start
					}
					if !missedAt.IsZero() && !start.Before(missedAt.Add(indexLag)) {
						missedAt = time.Time{}
					}
					mu.Unlock()
					if res.Truncated {
						rt.Hintf("Warning: the catch-up search found more than it could look at: some items may be missing (raise --max-conversations).")
					}
					if c := coveredUntil(); c != "" {
						p.advance(c)
					}
					return
				case stream.Err() != nil:
					return
				case slackapi.IsTransient(err):
					delay = min(max(2*delay, retryDelay), maxRetryDelay)
					rt.Hintf("Cannot look for what came meanwhile (%v): trying again in %s.", err, delay)
				default:
					fail(err)
					return
				}
			}
		})
	}

	var (
		w           *inbox.Waiter
		connections int
	)
	// keepCursor moves the cursor along while the stream is live, from
	// the time p is set.
	keepCursor := func() {
		catchUps.Go(func() {
			t := time.NewTicker(min(clockStep, saveEvery))
			defer t.Stop()
			last := now()
			for {
				select {
				case <-stream.Done():
					return
				case <-t.C:
					if now().Sub(last) < saveEvery {
						continue
					}
					last = now()
					if c := coveredUntil(); c != "" {
						p.advance(c)
					}
				}
			}
		})
	}
	_, err := clictx.WithAutoRefresh(stream, rt, func() (struct{}, error) {
		r, err := rt.Client(stream, ws)
		if err != nil {
			return struct{}{}, err
		}
		opts := streamOptions
		opts.OnConnect = func(gap time.Duration) {
			connections++
			mu.Lock()
			connected, lastHello = true, now()
			mu.Unlock()
			switch {
			case gap > 0:
				rt.Hintf("Reconnected after %s: looking for what came meanwhile.", gap.Round(time.Second))
			case connections == 1:
				rt.Hintf("Connected to %s: watching the inbox since %s.", cmp.Or(r.WorkspaceURL, "Slack"), messages.FormatTime(p.after, nil))
			}
			if connections > 1 {
				w.Reconnected()
			}
			if connections == 1 {
				// What came while no watcher ran, at once.
				catchUp(w, 0)
			}
			// What came just before the connection opened, once
			// Slack's search has indexed it.
			catchUp(w, indexLag)
		}
		opts.OnDisconnect = func(err error) {
			mu.Lock()
			connected = false
			mu.Unlock()
			rt.Hintf("Connection lost (%v): reconnecting.", err)
		}
		opts.OnRetry = func(err error, wait time.Duration) { rt.Hintf("%s", rtm.RetryHint(err, wait)) }
		if p == nil {
			// Started while the network (or the VPN) is down, it waits
			// for it as the stream does.
			err = rtm.RetrySetup(stream, opts, func() error {
				var err error
				p, err = newPrinter(rt, a, r.WorkspaceURL)
				if err != nil {
					return err
				}
				w, err = inbox.NewWaiter(stream, r.Client, p.after, a.opts)
				return err
			})
			if err == nil {
				keepCursor()
			}
		} else {
			// New credentials: a new Waiter, from the same cursor, and
			// what came since the old stream ended is looked for.
			connections = 0
			err = rtm.RetrySetup(stream, opts, func() error {
				var err error
				w, err = inbox.NewWaiter(stream, r.Client, w.Cursor(), a.opts)
				return err
			})
		}
		if err != nil {
			return struct{}{}, err
		}
		err = rtm.Stream(stream, r.Client, opts, func(raw map[string]any) error {
			item, err := w.Message(stream, raw)
			switch {
			case err == nil:
			case stream.Err() == nil && slackapi.IsTransient(err):
				rt.Hintf("Cannot judge a message (%v): looking for it again in %s.", err, retryDelay)
				mu.Lock()
				if missedAt.IsZero() {
					missedAt = now()
				}
				mu.Unlock()
				catchUp(w, retryDelay)
				return nil
			default:
				return err
			}
			if item != nil {
				return p.emit([]inbox.Item{*item})
			}
			return nil
		})
		mu.Lock()
		connected = false
		mu.Unlock()
		return struct{}{}, err
	})
	stopStream()
	catchUps.Wait()
	stopMu.Lock()
	defer stopMu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if stopErr != nil {
		return stopErr
	}
	if err == nil {
		// Stream only returns nil once its context is done.
		err = fmt.Errorf("the real-time connection ended")
	}
	return err
}

// newPrinter reads the state file and picks the cursor to start from.
func newPrinter(rt *clictx.Context, a watchArgs, workspaceURL string) (*printer, error) {
	p := &printer{rt: rt, exclude: a.exclude, printed: map[string]string{}}
	if a.state != "" {
		p.path = watchStatePath(a.state, workspaceURL)
		if p.path == "" {
			rt.Hintf("Warning: the workspace is unknown: no state file is kept.")
		}
	}
	var st watchState
	if p.path != "" {
		var err error
		if st, err = loadWatchState(p.path); err != nil {
			rt.Hintf("Warning: cannot read the state file, starting afresh: %v", err)
			st = watchState{}
		}
	}
	maps.Copy(p.printed, st.Printed)
	p.after = cmp.Or(a.since, st.After)
	if p.after == "" {
		p.after = tsOf(now())
	}
	if oldest := tsOf(now().Add(-maxResume)); a.since == "" && messages.CompareTS(p.after, oldest) < 0 {
		rt.Hintf("The state file was last saved before %s: resuming from then.", messages.FormatTime(oldest, nil))
		p.after = oldest
	}
	return p, nil
}
