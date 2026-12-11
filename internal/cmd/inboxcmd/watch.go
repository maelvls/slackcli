package inboxcmd

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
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
	"github.com/maelvls/slackcli/internal/slack/enrich"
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
	coverMargin = 3 * time.Minute
	// wakeHold is how long the cursor stays put once the machine woke up:
	// a connection that died during the sleep is taken for live until the
	// stream notices, which takes up to its read timeout (75s).
	wakeHold = 2 * time.Minute
)

const (
	// wakeJump is how far the wall clock must have run ahead of the
	// monotonic one, which stands still while the machine sleeps, for the
	// machine to be taken to have slept.
	wakeJump = 10 * time.Second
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
--no-state), it starts at --since, by default now; a state file with a
cursor wins over --since, so that the same command re-armed does not
look back again (use --no-state to force --since). While the catch-up
searches are truncated (more to look at than --max-conversations), the
cursor does not move, so that the next run looks again.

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
			// "D1, D2" is two IDs, not "D1" and " D2".
			for i, id := range exclude {
				exclude[i] = strings.TrimSpace(id)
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
	cmd.Flags().StringVar(&since, "since", "", "Where to start without a saved cursor (first run, --no-state): a Slack ts, a number of days or hours (3d, 12h), or a day (2026-01-31); by default, now")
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
	// saveFailed is whether the last write of the state file failed,
	// so that a failure is told once, and so is the recovery.
	saveFailed bool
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
	// Not cachefile.Write, which drops errors: a state that cannot be
	// saved means duplicates or gaps at the next run, to be told.
	switch err := writeFile(p.path, data); {
	case err != nil && !p.saveFailed:
		p.saveFailed = true
		p.rt.Hintf("Warning: cannot save the state file, a restart will not resume from here: %v", err)
	case err == nil && p.saveFailed:
		p.saveFailed = false
		p.rt.Hintf("The state file is saved again.")
	}
}

// writeFile replaces path with data atomically, the directory created
// 0700 and the file 0600.
func writeFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func runWatch(ctx context.Context, rt *clictx.Context, a watchArgs) error {
	// Read once, here: tests change them between runs.
	clockStep, indexLag, retryDelay, saveEvery, coverMargin, wakeHold := clockStep, indexLag, retryDelay, saveEvery, coverMargin, wakeHold
	ws := rt.EffectiveWorkspace(a.workspace)

	var (
		p *printer
		// cursor is what every Waiter starts from: the cursor of the run,
		// kept by the Waiters made for new credentials.
		cursor string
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
		// succeeded started. missedAt is when the newest message that
		// could not be judged, and was not looked for since, came, and
		// missLoop whether a catch-up for it is under way.
		connected, missLoop              bool
		lastHello, lastCatchUp, missedAt time.Time
		// lastWall and lastMono are the clock when coveredUntil last read
		// it, without and with its monotonic reading; holdUntil is until
		// when the cursor stays put after the machine slept.
		lastWall, lastMono, holdUntil time.Time
	)
	// coveredUntil returns how far everything was looked at, "" when it
	// cannot say: the stream is up, the catch-up after its hello ran late
	// enough for Slack's search index, no message waits to be looked for
	// again, and the machine did not just wake up.
	coveredUntil := func() string {
		mu.Lock()
		defer mu.Unlock()
		t := now()
		if !lastMono.IsZero() && t.Round(0).Sub(lastWall)-t.Sub(lastMono) > wakeJump {
			// The machine slept: the connection may have died meanwhile
			// without the stream knowing yet.
			holdUntil = t.Add(wakeHold)
		}
		lastWall, lastMono = t.Round(0), t
		if !connected || lastCatchUp.Before(lastHello.Add(indexLag)) || !missedAt.IsZero() || t.Before(holdUntil) {
			return ""
		}
		return tsOf(t.Add(-coverMargin))
	}
	// collect gives a call its own collector for the lookups it could not
	// do (users left unnamed by a rate limit), and returns the function
	// that writes them on stderr: a command that never ends cannot leave
	// them for its result.
	collect := func(parent context.Context) (context.Context, func()) {
		c, warnings := enrich.Collect(parent)
		return c, func() {
			for _, msg := range warnings.List() {
				rt.Hintf("Warning: %s", msg)
			}
		}
	}

	// catchUps holds every goroutine that may print or save the state:
	// all of them end before the command does.
	var catchUps sync.WaitGroup
	defer catchUps.Wait()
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
					// At every tick, for coveredUntil to see a sleep of
					// the machine before the cursor moves.
					c := coveredUntil()
					if c == "" || now().Sub(last) < saveEvery {
						continue
					}
					last = now()
					p.advance(c)
				}
			}
		})
	}

	// connectedNow is whether the last stream opened: credentials that
	// Slack rejects after they worked are worth refreshing once more.
	var connectedNow bool
	work := func() (struct{}, error) {
		connectedNow = false
		r, err := rt.Client(stream, ws)
		if err != nil {
			return struct{}{}, err
		}
		if _, fromEnv, _ := clictx.EnvAuth(); ws == "" && r.WorkspaceURL != "" && !fromEnv {
			// Pinned: the printer and its state file belong to this
			// workspace, whatever the default becomes during the run (a
			// refresh reloads the store).
			ws = r.WorkspaceURL
		}
		if p == nil {
			// Once, before any wait for the network: without a state
			// file, the cursor is when the command started.
			if p, err = newPrinter(rt, a, r.WorkspaceURL); err != nil {
				return struct{}{}, err
			}
			cursor = p.after
			// Saved at once: a run stopped before it could connect
			// (the VPN down until the Monitor timed out) leaves the
			// next one this cursor, not a later "now".
			p.advance(cursor)
			keepCursor()
		}
		// gen ends with this stream, and so do the catch-ups of its
		// Waiter: once Slack rejected its credentials, they must not end
		// the command while new ones are tried. A catch-up that meets
		// rejected credentials ends gen with them, for them to be
		// refreshed like those the stream meets.
		gen, stopGen := context.WithCancelCause(stream)
		defer stopGen(nil)
		var w *inbox.Waiter
		// catchUp looks for what the stream may have missed, after
		// delay; a transient failure is tried again later. missed is for
		// the messages that could not be judged: one such catch-up runs
		// at a time, until it covers the newest of them.
		catchUp := func(delay time.Duration, missed bool) {
			catchUps.Go(func() {
				endMiss := func() {
					if missed {
						mu.Lock()
						missLoop = false
						mu.Unlock()
					}
				}
				for {
					if delay > 0 {
						t := time.NewTimer(delay)
						select {
						case <-gen.Done():
							t.Stop()
							endMiss()
							return
						case <-t.C:
						}
					}
					start := now()
					c, flush := collect(gen)
					res, err := w.CatchUp(c)
					flush()
					switch {
					case err == nil:
						if err := p.emit(res.Items); err != nil {
							endMiss()
							fail(err)
							return
						}
						mu.Lock()
						// A truncated search did not look at everything:
						// it covers nothing, so that the cursor stays and
						// the next run looks again.
						if !res.Truncated && start.After(lastCatchUp) {
							lastCatchUp = start
						}
						if !res.Truncated && !missedAt.IsZero() && !start.Before(missedAt.Add(indexLag)) {
							missedAt = time.Time{}
						}
						// A message that could not be judged too late for
						// this search is looked for again.
						again := missed && !missedAt.IsZero()
						if missed && !again {
							missLoop = false
						}
						mu.Unlock()
						if res.Truncated {
							rt.Hintf("Warning: the catch-up search found more than it could look at: some items may be missing (raise --max-conversations).")
						}
						if c := coveredUntil(); c != "" {
							p.advance(c)
						}
						if !again {
							return
						}
						delay = retryDelay
					case gen.Err() != nil:
						endMiss()
						return
					case slackapi.IsTransient(err):
						delay = min(max(2*delay, retryDelay), maxRetryDelay)
						rt.Hintf("Cannot look for what came meanwhile (%v): trying again in %s.", err, delay)
					case slackapi.IsAuthError(err):
						endMiss()
						stopGen(err)
						return
					default:
						endMiss()
						fail(err)
						return
					}
				}
			})
		}

		connections := 0
		opts := streamOptions
		opts.OnConnect = func(gap time.Duration) {
			connections++
			connectedNow = true
			mu.Lock()
			connected, lastHello = true, now()
			mu.Unlock()
			switch {
			case gap > 0:
				rt.Hintf("Reconnected after %s: looking for what came meanwhile.", gap.Round(time.Second))
			case connections == 1:
				rt.Hintf("Connected to %s: watching the inbox since %s.", cmp.Or(r.WorkspaceURL, "Slack"), messages.FormatTime(cursor, nil))
			}
			if connections > 1 {
				w.Reconnected()
			}
			if connections == 1 {
				// What came while no watcher ran (or, with new
				// credentials, since the cursor), at once.
				catchUp(0, false)
			}
			// What came just before the connection opened, once
			// Slack's search has indexed it.
			catchUp(indexLag, false)
		}
		opts.OnDisconnect = func(err error) {
			mu.Lock()
			connected = false
			mu.Unlock()
			rt.Hintf("Connection lost (%v): reconnecting.", err)
		}
		opts.OnRetry = func(err error, wait time.Duration) { rt.Hintf("%s", rtm.RetryHint(err, wait)) }
		// Started while the network (or the VPN) is down, it waits for it
		// as the stream does.
		err = rtm.RetrySetup(gen, opts, func() error {
			var err error
			w, err = inbox.NewWaiter(gen, r.Client, cursor, a.opts)
			return err
		})
		if err != nil {
			return struct{}{}, err
		}
		err = rtm.Stream(gen, r.Client, opts, func(raw map[string]any) error {
			c, flush := collect(gen)
			item, err := w.Message(c, raw)
			flush()
			switch {
			case err == nil:
			case gen.Err() != nil:
				return nil
			case slackapi.IsTransient(err):
				rt.Hintf("Cannot judge a message (%v): looking for it again in %s.", err, retryDelay)
				mu.Lock()
				missedAt = now()
				schedule := !missLoop
				missLoop = true
				mu.Unlock()
				if schedule {
					catchUp(retryDelay, true)
				}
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
		if err == nil && stream.Err() == nil {
			// A catch-up met credentials that Slack rejects.
			err = context.Cause(gen)
		}
		return struct{}{}, err
	}
	var err error
	for {
		_, err = clictx.WithAutoRefresh(stream, rt, work)
		// WithAutoRefresh refreshes once: credentials that worked, then
		// were rejected again (a session signed out after hours of
		// watching), are worth another try.
		if !connectedNow || stream.Err() != nil || !slackapi.IsAuthError(err) {
			break
		}
		rt.Hintf("Slack rejected the credentials (%v): looking for new ones.", err)
	}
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
	p.after = cmp.Or(st.After, a.since)
	if p.after == "" {
		p.after = tsOf(now())
	}
	if oldest := tsOf(now().Add(-maxResume)); st.After != "" && messages.CompareTS(p.after, oldest) < 0 {
		rt.Hintf("The state file was last saved before %s: resuming from then.", messages.FormatTime(oldest, nil))
		p.after = oldest
	}
	return p, nil
}
