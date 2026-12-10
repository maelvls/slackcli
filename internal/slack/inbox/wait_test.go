package inbox

import (
	"context"
	"testing"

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
	lookups := map[string]int{}
	client := slackapi.NewFake(func(_ context.Context, method string, params map[string]any) (map[string]any, error) {
		if method != "conversations.info" {
			t.Fatalf("unexpected call %s", method)
		}
		id := params["channel"].(string)
		lookups[id]++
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
}
