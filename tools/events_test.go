package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/thekuwayama/el-mcp-server/echonet"
)

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// newTestEventHub returns a hub without network access, whose devices
// announce only EPCs 80 and DA, and counters of its listener's use.
func newTestEventHub() (h *eventHub, opened, closed *atomic.Int32) {
	opened, closed = new(atomic.Int32), new(atomic.Int32)
	h = newEventHub()
	h.listen = func(func(string, *echonet.Frame)) (io.Closer, error) {
		opened.Add(1)
		return closerFunc(func() error { closed.Add(1); return nil }), nil
	}
	h.announcementMap = func(context.Context, string, uint32) ([]byte, error) {
		return []byte{0x80, 0xDA}, nil
	}
	return h, opened, closed
}

func infFrame(eoj uint32, epc byte, edt ...byte) *echonet.Frame {
	return &echonet.Frame{SEOJ: eoj, ESV: echonet.ESVInf, Props: []echonet.Property{{EPC: epc, EDT: edt}}}
}

func mustPoll(t *testing.T, h *eventHub, p pollEventsParams) *pollEventsResult {
	t.Helper()
	p.Name = propertyAnnouncedEvent
	res, err := h.poll(context.Background(), &p)
	if err != nil {
		t.Fatalf("poll() error = %v", err)
	}
	return res
}

func edts(res *pollEventsResult) []string {
	s := []string{}
	for _, e := range res.Events {
		s = append(s, e.Data.EDTHex)
	}
	return s
}

func wantCode(t *testing.T, err error, code int64) {
	t.Helper()
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != code {
		t.Errorf("error = %v, want code %d", err, code)
	}
}

func TestEventPoll(t *testing.T) {
	h, _, _ := newTestEventHub()
	args := json.RawMessage(`{"ip":"192.0.2.1","eoj":"027D01","epc":"DA"}`)

	first := mustPoll(t, h, pollEventsParams{Arguments: args})
	if len(first.Events) != 0 || first.Truncated || first.HasMore || first.NextPollMs != 2000 {
		t.Errorf("first poll = %+v, want an empty result", first)
	}

	h.receiveINF("192.0.2.2", infFrame(0x027D01, 0xDA, 0x41)) // other device
	h.receiveINF("192.0.2.1", infFrame(0x027901, 0xDA, 0x42)) // other object
	h.receiveINF("192.0.2.1", infFrame(0x027D01, 0x80, 0x30)) // other property
	h.receiveINF("192.0.2.1", infFrame(0x027D01, 0xDA, 0x44))

	res := mustPoll(t, h, pollEventsParams{Arguments: args, Cursor: &first.Cursor})
	if len(res.Events) != 1 {
		t.Fatalf("events = %+v, want 1", res.Events)
	}
	want := announcedPropertyOut{IP: "192.0.2.1", EOJ: "027D01", ClassName: "蓄電池", EPC: "DA", EPCName: "運転モード設定", EDTHex: "44", State: "待機"}
	if got := res.Events[0].Data; got != want {
		t.Errorf("data = %+v, want %+v", got, want)
	}
	if again := mustPoll(t, h, pollEventsParams{Arguments: args, Cursor: &res.Cursor}); len(again.Events) != 0 {
		t.Errorf("events were delivered twice: %+v", again.Events)
	}

	all := mustPoll(t, h, pollEventsParams{Cursor: &first.Cursor})
	if got := edts(all); !slices.Equal(got, []string{"41", "42", "30", "44"}) {
		t.Errorf("events without arguments = %v", got)
	}
	byValue := mustPoll(t, h, pollEventsParams{Arguments: json.RawMessage(`{"edt":"30"}`), Cursor: &first.Cursor})
	if got := edts(byValue); !slices.Equal(got, []string{"30"}) {
		t.Errorf("events with edt 30 = %v", got)
	}
}

func TestEventPollMaxEvents(t *testing.T) {
	h, _, _ := newTestEventHub()
	cursor := mustPoll(t, h, pollEventsParams{}).Cursor
	for i := range byte(3) {
		h.receiveINF("192.0.2.1", infFrame(0x013001, 0x80, i))
	}
	limit := 2
	res := mustPoll(t, h, pollEventsParams{Cursor: &cursor, MaxEvents: &limit})
	if got := edts(res); !slices.Equal(got, []string{"00", "01"}) || !res.HasMore {
		t.Errorf("first batch = %v, hasMore = %v", got, res.HasMore)
	}
	res = mustPoll(t, h, pollEventsParams{Cursor: &res.Cursor, MaxEvents: &limit})
	if got := edts(res); !slices.Equal(got, []string{"02"}) || res.HasMore {
		t.Errorf("second batch = %v, hasMore = %v", got, res.HasMore)
	}
}

func TestEventPollGaps(t *testing.T) {
	t.Run("buffer overflow", func(t *testing.T) {
		h, _, _ := newTestEventHub()
		cursor := mustPoll(t, h, pollEventsParams{}).Cursor
		for range eventBufferSize + 1 {
			h.receiveINF("192.0.2.1", infFrame(0x013001, 0x80, 0x30))
		}
		res := mustPoll(t, h, pollEventsParams{Cursor: &cursor})
		if !res.Truncated || !res.HasMore || len(res.Events) != 0 {
			t.Errorf("truncated = %v, hasMore = %v, %d events", res.Truncated, res.HasMore, len(res.Events))
		}
		res = mustPoll(t, h, pollEventsParams{Cursor: &res.Cursor})
		if res.Truncated || len(res.Events) != defaultMaxEvents {
			t.Errorf("after the gap: truncated = %v, %d events", res.Truncated, len(res.Events))
		}
	})
	t.Run("maxAgeMs", func(t *testing.T) {
		h, _, _ := newTestEventHub()
		cursor := mustPoll(t, h, pollEventsParams{}).Cursor
		h.receiveINF("192.0.2.1", infFrame(0x013001, 0x80, 0x30))
		h.receiveINF("192.0.2.1", infFrame(0x013001, 0x80, 0x31))
		h.buffer[0].time = time.Now().Add(-time.Hour)
		age := int64(60_000)
		res := mustPoll(t, h, pollEventsParams{Cursor: &cursor, MaxAgeMs: &age})
		if !res.Truncated || !res.HasMore {
			t.Errorf("truncated = %v, hasMore = %v, want both", res.Truncated, res.HasMore)
		}
		res = mustPoll(t, h, pollEventsParams{Cursor: &res.Cursor, MaxAgeMs: &age})
		if got := edts(res); !slices.Equal(got, []string{"31"}) {
			t.Errorf("events = %v, want only the recent one", got)
		}
	})
	for _, cursor := range []string{"", "junk", "000000000000-0"} {
		t.Run("unknown cursor "+cursor, func(t *testing.T) {
			h, _, _ := newTestEventHub()
			if res := mustPoll(t, h, pollEventsParams{Cursor: &cursor}); !res.Truncated || res.Cursor == cursor {
				t.Errorf("result = %+v, want a fresh cursor and truncated", res)
			}
		})
	}
}

func TestEventPollRejects(t *testing.T) {
	zero, negative := 0, int64(-1)
	tests := []struct {
		name   string
		params pollEventsParams
		code   int64
	}{
		{"unknown event", pollEventsParams{Name: "other"}, codeEventNotFound},
		{"unknown argument", pollEventsParams{Arguments: json.RawMessage(`{"foo":"1"}`)}, jsonrpc.CodeInvalidParams},
		{"bad ip", pollEventsParams{Arguments: json.RawMessage(`{"ip":"x"}`)}, jsonrpc.CodeInvalidParams},
		{"bad eoj", pollEventsParams{Arguments: json.RawMessage(`{"eoj":"1"}`)}, jsonrpc.CodeInvalidParams},
		{"bad epc", pollEventsParams{Arguments: json.RawMessage(`{"epc":"ZZ"}`)}, jsonrpc.CodeInvalidParams},
		{"bad edt", pollEventsParams{Arguments: json.RawMessage(`{"edt":""}`)}, jsonrpc.CodeInvalidParams},
		{"maxEvents", pollEventsParams{MaxEvents: &zero}, jsonrpc.CodeInvalidParams},
		{"maxAgeMs", pollEventsParams{MaxAgeMs: &negative}, jsonrpc.CodeInvalidParams},
		{"property not announced", pollEventsParams{Arguments: json.RawMessage(`{"ip":"192.0.2.1","eoj":"027D","epc":"E4"}`)}, jsonrpc.CodeInvalidParams},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, opened, _ := newTestEventHub()
			if tt.params.Name == "" {
				tt.params.Name = propertyAnnouncedEvent
			}
			_, err := h.poll(context.Background(), &tt.params)
			wantCode(t, err, tt.code)
			if opened.Load() != 0 {
				t.Error("a rejected poll started listening")
			}
		})
	}
}

// TestEventPollUnknownAnnouncementMap checks that a device that cannot tell
// what it announces does not block the subscription.
func TestEventPollUnknownAnnouncementMap(t *testing.T) {
	h, _, _ := newTestEventHub()
	h.announcementMap = func(context.Context, string, uint32) ([]byte, error) {
		return nil, echonet.ErrPropertyNotAvailable
	}
	mustPoll(t, h, pollEventsParams{Arguments: json.RawMessage(`{"ip":"192.0.2.1","eoj":"027D","epc":"E4"}`)})
}

func TestEventHubListenError(t *testing.T) {
	h, _, _ := newTestEventHub()
	h.listen = func(func(string, *echonet.Frame)) (io.Closer, error) { return nil, errors.New("in use") }
	_, err := h.poll(context.Background(), &pollEventsParams{Name: propertyAnnouncedEvent})
	wantCode(t, err, codeResourceExhausted)
}

func TestEventHubStopsWhenIdle(t *testing.T) {
	h, opened, closed := newTestEventHub()
	h.idleTimeout = 100 * time.Millisecond
	cursor := mustPoll(t, h, pollEventsParams{}).Cursor
	for range 5 { // keeps listening while polled
		time.Sleep(20 * time.Millisecond)
		mustPoll(t, h, pollEventsParams{Cursor: &cursor})
	}
	if opened.Load() != 1 {
		t.Errorf("opened %d times while polling, want 1", opened.Load())
	}
	for deadline := time.Now().Add(5 * time.Second); closed.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("still listening after the idle timeout")
		}
	}
	if res := mustPoll(t, h, pollEventsParams{Cursor: &cursor}); !res.Truncated || opened.Load() != 2 {
		t.Errorf("after a restart: truncated = %v, opened = %d, want true and 2", res.Truncated, opened.Load())
	}
}

func TestListEvents(t *testing.T) {
	res, err := listEvents(context.Background(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"resultType":"complete"`, `"name":"property.announced"`, `"delivery":["poll"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("events/list result lacks %s: %s", want, b)
		}
	}
}
