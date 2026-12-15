package messagecmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/maelvls/slackcli/internal/appinfo"
	"github.com/maelvls/slackcli/internal/cmd/cmdutil"
	"github.com/maelvls/slackcli/internal/jsonx"
	"github.com/maelvls/slackcli/internal/slack/messages"
	"github.com/maelvls/slackcli/internal/slack/scheduled"
	"github.com/maelvls/slackcli/internal/slack/slacktext"
	"github.com/maelvls/slackcli/internal/slack/slackurl"
	"github.com/maelvls/slackcli/internal/slack/upload"
	"github.com/maelvls/slackcli/internal/slackapi"
)

type sendOptions struct {
	workspace string
	// text is --text, the hidden alternative to the positional [text].
	text           string
	threadTS       string
	replyBroadcast bool
	attach         []string
	blocks         string
	schedule       string
	scheduleIn     string
	unfurl         bool
	// noUnfurl is --no-unfurl, the opt-in from before previews were off
	// by default. It defaults to true: only --no-unfurl=false asks for
	// previews, as it did then.
	noUnfurl bool
}

// previews says whether Slack may add link and media previews: --unfurl,
// or --no-unfurl=false in a script written before they were off by
// default.
func (o sendOptions) previews() bool { return o.unfurl || !o.noUnfurl }

// sendResult is the output of "send": ts and permalink for a posted
// message, scheduled_message_id and post_at for a scheduled one, files for
// an upload (Slack does not say which message carries them).
type sendResult struct {
	OK                 bool          `json:"ok"`
	ChannelID          string        `json:"channel_id"`
	TS                 string        `json:"ts"`
	ScheduledMessageID string        `json:"scheduled_message_id"`
	PostAt             int64         `json:"post_at,omitempty"`
	ThreadTS           string        `json:"thread_ts"`
	Permalink          string        `json:"permalink"`
	Files              []upload.File `json:"files"`
}

func (c *command) newSend() *cobra.Command {
	var opts sendOptions
	cmd := &cobra.Command{
		Use:   "send <target> [text] [flags]",
		Short: "Send or schedule a message (optionally into a thread)",
		Long: fmt.Sprintf(`Send or schedule a message (optionally into a thread).

<target> is one of:
  a Slack message URL       reply in the thread of that message
  #name, name, channel ID   post to that channel (reply with --thread-ts)
  a user ID (U…/W…)         post to the direct message with that user
With a message URL, --thread-ts is redundant: it may repeat the thread of
that message but not name another one.

[text] is Slack mrkdwn: *bold*, _italic_, `+"`code`"+`, <https://example.com|label>,
<@U123> or @U123 mentions, @here/@channel. Bullet and numbered lists are sent
as real Slack lists. It is required unless --attach or --blocks is given.

Prints {ok, channel_id, ts, thread_ts, permalink}; with --schedule/--schedule-in
{ok, channel_id, scheduled_message_id, post_at, thread_ts}; with --attach
{ok, channel_id, thread_ts, files}. "permalink" is only left out, with a
warning in "warnings", when Slack would not give it for a token that names no
workspace: the message is sent all the same.

[text] of several words may start with a dash ("- one\n- two"). A single word
that looks like a flag ("-1", "--force") must come after "--":
  %[2]s message send <target> -- "-1"

With --attach the command does not time out: uploads can be long (an upload
that makes no progress still fails).

--schedule and --schedule-in use chat.scheduleMessage, which Slack documents
for app tokens (xoxb-/xoxp-) only: when Slack refuses it to a browser
session, nothing is sent and the error says what to do instead.

In safe mode (--safe-mode or %[1]s=1) nothing is posted: the
compose editor opens with the text for a human to review and send. --attach,
--blocks, --schedule, --schedule-in and --reply-broadcast are refused in safe
mode, and so is running in CI or without a browser, where no editor can open:
the editor's link is never printed in safe mode.`, appinfo.EnvName("SAFE_MODE"), appinfo.Name),
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			text := opts.text
			if len(args) == 2 {
				if cmd.Flags().Changed("text") {
					return errors.New("the text is given twice, as [text] and with --text: pass it once")
				}
				text = args[1]
			}
			return c.runSend(cmd, args[0], text, opts)
		},
	}
	cmdutil.AddTargetWorkspaceFlag(cmd, &opts.workspace)
	f := cmd.Flags()
	f.StringVar(&opts.threadTS, "thread-ts", "", "Thread root ts to reply to, for channel targets and user-ID targets; redundant with a message URL target, which already says which thread to reply in and which it must not contradict")
	f.BoolVar(&opts.replyBroadcast, "reply-broadcast", false, "Also show this thread reply in the channel (requires --thread-ts for channel targets; a message URL target supplies the thread; not supported for user-ID/DM targets; cannot be combined with --attach)")
	f.StringArrayVar(&opts.attach, "attach", nil, "Attach a local file (repeatable; all files go in one message); [text] becomes the files' comment, sent as plain mrkdwn without automatic list conversion. Cannot be combined with --blocks, --schedule, --schedule-in, --reply-broadcast or --unfurl; Slack decides on previews for the comment")
	f.StringVar(&opts.blocks, "blocks", "", blocksUsage+". Cannot be combined with --attach")
	f.StringVar(&opts.schedule, "schedule", "", "Send later, at "+scheduled.AtHelp+"; within 120 days. Cannot be combined with --schedule-in or --attach")
	f.StringVar(&opts.scheduleIn, "schedule-in", "", "Send later, after "+scheduled.InHelp+" of this process; within 120 days. Cannot be combined with --schedule or --attach")
	f.BoolVar(&opts.unfurl, "unfurl", false, "Let Slack add link and media previews, which are suppressed by default. Cannot be combined with --attach")
	// --no-unfurl was the opt-in before previews were off by default:
	// still accepted so that existing scripts keep working.
	f.BoolVar(&opts.noUnfurl, "no-unfurl", true, "Suppress link and media previews (the default)")
	_ = f.MarkHidden("no-unfurl")
	cmd.MarkFlagsMutuallyExclusive("unfurl", "no-unfurl")
	// agent-slack had --text, and agents still reach for it: it is taken
	// for the positional [text], which the help documents alone.
	f.StringVar(&opts.text, "text", "", "The message text: an alternative to the positional [text]")
	_ = f.MarkHidden("text")
	// [text] may start with "- ".
	return cmdutil.AllowDashText(cmd)
}

func (c *command) runSend(cmd *cobra.Command, targetInput, text string, opts sendOptions) error {
	ctx := cmd.Context()
	changed := cmd.Flags().Changed

	attach := cmdutil.AttachPaths(opts.attach)
	hasAttach, hasBlocks := len(attach) > 0, changed("blocks")
	hasSchedule, hasScheduleIn := changed("schedule"), changed("schedule-in")

	// Everything that can be decided from the command line is checked
	// before anything is read, resolved or sent.
	switch {
	case changed("attach") && !hasAttach:
		return errors.New("--attach needs a file path, got an empty value")
	case hasBlocks && strings.TrimSpace(opts.blocks) == "":
		return errors.New(`--blocks needs a file path (or "-" for stdin), got an empty value`)
	case hasSchedule && strings.TrimSpace(opts.schedule) == "":
		return errors.New("--schedule needs a time, got an empty value: pass " + scheduled.AtHelp)
	case hasScheduleIn && strings.TrimSpace(opts.scheduleIn) == "":
		return errors.New("--schedule-in needs a duration or a day, got an empty value: pass " + scheduled.InHelp)
	case strings.TrimSpace(text) == "" && !hasAttach && !hasBlocks:
		return errors.New(missingTextMessage(cmd))
	}
	threadTS, err := cmdutil.ParseTS("--thread-ts", opts.threadTS)
	if err != nil {
		return err
	}

	if c.rt.SafeMode() {
		// The editor resolves the target itself.
		payload, err := c.redirectSendToCompose(ctx, targetInput, text, opts, redirectFlags{
			attach: hasAttach, blocks: hasBlocks, schedule: hasSchedule, scheduleIn: hasScheduleIn,
		})
		if err != nil {
			return err
		}
		return c.rt.Print(payload)
	}

	target, err := cmdutil.ParseTarget(c.rt, targetInput, opts.workspace)
	if err != nil {
		return err
	}

	switch {
	case hasBlocks && hasAttach:
		return errors.New("--blocks cannot be combined with --attach (Slack file uploads only take a plain-text comment)")
	case opts.replyBroadcast && hasAttach:
		return errors.New("--reply-broadcast cannot be combined with --attach (Slack file uploads do not support thread broadcasts)")
	case hasSchedule && hasScheduleIn:
		return errors.New("--schedule and --schedule-in are mutually exclusive")
	case (hasSchedule || hasScheduleIn) && hasAttach:
		return errors.New("--schedule/--schedule-in cannot be combined with --attach (Slack scheduled messages do not support file uploads)")
	case opts.unfurl && hasAttach:
		return errors.New("--unfurl cannot be combined with --attach (Slack file uploads do not accept unfurl parameters)")
	case changed("no-unfurl") && opts.noUnfurl && hasAttach:
		// Slack decides on previews for the files' comment: an explicit
		// request to suppress them cannot be honoured.
		return errors.New("--no-unfurl cannot be combined with --attach (Slack file uploads do not accept unfurl parameters)")
	}
	switch target.Kind {
	case slackurl.TargetURL:
		// The thread is the URL's; --thread-ts is checked against it once
		// the message has been fetched (Target.ThreadTS).
	case slackurl.TargetUser:
		if opts.replyBroadcast {
			return errors.New("--reply-broadcast is not supported for DM targets")
		}
	default:
		if opts.replyBroadcast && threadTS == "" {
			return errors.New("--reply-broadcast requires --thread-ts for channel targets")
		}
	}

	msg := outgoing{
		text:           slacktext.FormatOutboundText(text),
		threadTS:       threadTS,
		replyBroadcast: opts.replyBroadcast,
		attach:         attach,
		unfurl:         opts.previews(),
	}
	msg.postAt, _, err = scheduled.ResolvePostAt(opts.schedule, opts.scheduleIn, c.now(), nil)
	if err != nil {
		return err
	}
	if hasAttach {
		// A typo in a path must fail before a channel is resolved or a DM
		// opened.
		if err := upload.Check(attach); err != nil {
			return err
		}
	}
	if hasBlocks {
		if msg.blocks, err = loadBlocks(cmd.InOrStdin(), opts.blocks); err != nil {
			return err
		}
	} else if text != "" {
		msg.blocks = slacktext.TextToRichTextBlocks(text)
	}
	if hasAttach {
		// An upload may take longer than the command timeout; its calls
		// have their own.
		c.rt.DisableTimeout()
	}

	result, err := cmdutil.WithTarget(ctx, c.rt, target, func(loc cmdutil.Located) (sendResult, error) {
		msg := msg
		// A message URL replies in the thread the linked message belongs
		// to (or starts one under it); --thread-ts may only repeat it.
		var err error
		if msg.threadTS, err = target.ThreadTS(ctx, loc.Client, threadTS); err != nil {
			return sendResult{}, err
		}
		return c.sendToChannel(ctx, loc, msg)
	})
	if err != nil {
		return err
	}
	return c.rt.Print(result)
}

// missingTextMessage says that "send" got nothing to send. When flags were
// given, one of them may be the text itself: a single word such as
// "--safe-mode" is read as a flag.
func missingTextMessage(cmd *cobra.Command) string {
	msg := "[text] is required unless --attach or --blocks is given"
	if cmd.Flags().NFlag() > 0 {
		msg += fmt.Sprintf(`; if the text is a single word starting with a dash, which is read as a flag, put it after "--": %s <target> -- "-1"`, cmd.CommandPath())
	}
	return msg
}

// outgoing is a message ready to be sent to a resolved conversation.
type outgoing struct {
	// text is escaped mrkdwn (slacktext.FormatOutboundText).
	text string
	// blocks is nil when the text alone is enough.
	blocks         []any
	threadTS       string
	replyBroadcast bool
	attach         []string
	// postAt, when non-zero, schedules the message (Unix seconds).
	postAt int64
	// unfurl lets Slack add link and media previews, which are off by
	// default: they clutter messages and the sender rarely notices them.
	unfurl bool
}

// chatParams are the parameters chat.postMessage and chat.scheduleMessage
// share.
func (m outgoing) chatParams(channelID string) map[string]any {
	params := map[string]any{"channel": channelID, "text": m.text}
	if m.threadTS != "" {
		params["thread_ts"] = m.threadTS
		if m.replyBroadcast {
			params["reply_broadcast"] = true
		}
	}
	if m.blocks != nil {
		params["blocks"] = m.blocks
	}
	if !m.unfurl {
		params["unfurl_links"], params["unfurl_media"] = false, false
	}
	return params
}

func (c *command) sendToChannel(ctx context.Context, loc cmdutil.Located, m outgoing) (sendResult, error) {
	result := sendResult{OK: true, ChannelID: loc.ChannelID, ThreadTS: m.threadTS}

	switch {
	case m.postAt != 0:
		params := m.chatParams(loc.ChannelID)
		params["post_at"] = m.postAt
		resp, err := loc.Client.API(ctx, "chat.scheduleMessage", params)
		if slackapi.IsErrorCode(err, "not_allowed_token_type") && loc.Client.Auth().IsBrowser() {
			return sendResult{}, explainScheduleRefused(err)
		}
		if err != nil {
			return sendResult{}, explainSendError(err, loc.ChannelID)
		}
		result.ChannelID = cmp.Or(jsonx.Str(resp["channel"]), loc.ChannelID)
		result.ScheduledMessageID = jsonx.Str(resp["scheduled_message_id"])
		result.PostAt = cmp.Or(scheduled.UnixSeconds(resp["post_at"]), m.postAt)
		if result.ScheduledMessageID == "" {
			c.rt.Warnf(`Slack accepted the scheduled message but returned no scheduled_message_id; find it with "%s message scheduled list".`, appinfo.Name)
		}

	case len(m.attach) == 0:
		resp, err := loc.Client.API(ctx, "chat.postMessage", m.chatParams(loc.ChannelID))
		if err != nil {
			return sendResult{}, explainSendError(err, loc.ChannelID)
		}
		result.ChannelID = cmp.Or(jsonx.Str(resp["channel"]), loc.ChannelID)
		result.TS = jsonx.Str(resp["ts"])
		// Never fails: the message is posted (see SentPermalink).
		result.Permalink = messages.SentPermalink(ctx, loc.Client, loc.WorkspaceURL, result.ChannelID, result.TS, m.threadTS)

	default:
		if m.blocks != nil {
			c.rt.Warnf("rich text formatting is not supported with file attachments; sending as plain text.")
		}
		uploaded, err := upload.ToChannel(ctx, loc.Client, upload.Destination{
			ChannelID:      loc.ChannelID,
			ThreadTS:       m.threadTS,
			InitialComment: m.text,
		}, m.attach)
		if err != nil {
			return sendResult{}, explainSendError(err, loc.ChannelID)
		}
		result.Files = uploaded
	}
	return result, nil
}

// explainScheduleRefused replaces Slack's refusal of chat.scheduleMessage
// to a browser session with what can be done instead. The Slack client
// schedules a message as a draft with a send time (drafts.create with
// date_scheduled); that is not done here, because nobody has checked yet
// what Slack does with such a draft written by another client.
func explainScheduleRefused(err error) error {
	return fmt.Errorf(`nothing was sent or scheduled: Slack refuses chat.scheduleMessage, which --schedule and --schedule-in use, to a browser session (the default credentials). `+
		`To schedule the message, leave it as a draft with "%[1]s message draft create <target> <text>" and schedule the draft in the Slack client (the arrow next to Send), `+
		`or schedule it with an app token that has chat:write (SLACK_TOKEN=xoxp-…): %[2]w`, appinfo.Name, err)
}

// explainSendError adds what to do about the Slack errors an agent is
// most likely to hit when posting. The codes that slackapi.APIError
// explains itself (not_in_channel, channel_not_found, ...) only get the
// channel here: a second explanation would say the same thing twice.
func explainSendError(err error, channelID string) error {
	switch {
	case slackapi.IsErrorCode(err, "not_in_channel", "channel_not_found"):
		return fmt.Errorf("posting to %s: %w", channelID, err)
	case slackapi.IsErrorCode(err, "is_archived"):
		return fmt.Errorf("channel %s is archived and cannot be posted to: %w", channelID, err)
	case slackapi.IsErrorCode(err, "thread_not_found"):
		return fmt.Errorf("the thread to reply to does not exist in %s: check --thread-ts (it must be the ts of a message of that channel): %w", channelID, err)
	case slackapi.IsErrorCode(err, "msg_too_long"):
		return fmt.Errorf("the message is too long for Slack (40,000 characters at most): split it, or send the content as a file with --attach: %w", err)
	case slackapi.IsErrorCode(err, "invalid_blocks", "invalid_blocks_format"):
		return fmt.Errorf("Slack rejected the blocks: check them against the Block Kit reference: %w", err)
	}
	return err
}
