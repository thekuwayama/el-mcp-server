package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/thekuwayama/el-mcp-server/echonet"
)

// EventsExtension is the identifier of the MCP Events extension (SEP-3415).
// go-sdk has no support for it yet (go-sdk#1598), so its poll delivery is
// implemented here with custom methods.
const EventsExtension = "io.modelcontextprotocol/events"

// propertyAnnouncedEvent is the event type for ECHONET Lite INF frames.
const propertyAnnouncedEvent = "property.announced"

const (
	// eventBufferSize is how many announcements are kept for polling clients.
	eventBufferSize = 1000
	// eventPollInterval is the polling interval recommended to clients.
	eventPollInterval = 2 * time.Second
	// eventIdleTimeout is how long UDP port 3610 stays bound after the last
	// poll. Polling clients do not say when they unsubscribe, so the port is
	// released once the next poll is overdue, with a second of grace.
	eventIdleTimeout = eventPollInterval + time.Second
	// defaultMaxEvents and maxMaxEvents bound one poll result.
	defaultMaxEvents = 50
	maxMaxEvents     = 200
	// announcementMapTimeout is the time allowed for reading EPC 9D when a
	// subscription starts.
	announcementMapTimeout = 3 * time.Second
	// announcementMapEPC is the status change announcement property map.
	announcementMapEPC = 0x9D
)

// Error codes defined by SEP-3415.
const (
	codeEventNotFound     = -32023
	codeResourceExhausted = -32025
)

type listEventsParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

type listEventsResult struct {
	mcp.ResultBase
	ResultType string      `json:"resultType"`
	Events     []eventType `json:"events"`
}

type eventType struct {
	Name          string         `json:"name"`
	Title         string         `json:"title,omitempty"`
	Description   string         `json:"description"`
	Delivery      []string       `json:"delivery"`
	InputSchema   map[string]any `json:"inputSchema"`
	PayloadSchema map[string]any `json:"payloadSchema"`
}

type pollEventsParams struct {
	mcp.ParamsBase
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Cursor    *string         `json:"cursor,omitempty"`
	MaxAgeMs  *int64          `json:"maxAgeMs,omitempty"`
	MaxEvents *int            `json:"maxEvents,omitempty"`
}

type pollEventsResult struct {
	mcp.ResultBase
	ResultType string            `json:"resultType"`
	Events     []eventOccurrence `json:"events"`
	Cursor     string            `json:"cursor"`
	Truncated  bool              `json:"truncated"`
	HasMore    bool              `json:"hasMore"`
	NextPollMs int64             `json:"nextPollMs"`
}

type eventOccurrence struct {
	EventID   string               `json:"eventId"`
	Name      string               `json:"name"`
	Timestamp string               `json:"timestamp"`
	Data      announcedPropertyOut `json:"data"`
}

type announcedPropertyOut struct {
	IP        string `json:"ip"`
	EOJ       string `json:"eoj"`
	ClassName string `json:"class_name,omitempty"`
	EPC       string `json:"epc"`
	EPCName   string `json:"epc_name,omitempty"`
	EDTHex    string `json:"edt_hex"`
	State     string `json:"state,omitempty"`
}

func stringProperty(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

var propertyAnnounced = eventType{
	Name:  propertyAnnouncedEvent,
	Title: "ECHONET Lite プロパティ値通知",
	Description: "LAN内のECHONET Lite機器がプロパティ値通知(INF)を送信したときに発生します。" +
		"通知されるのは、機器の状変アナウンスプロパティマップ(EPC 9D)に含まれるEPCだけです。" +
		"購読する前にget_propertyで対象機器のEPC 9Dを取得し、結果のepcsに目的のEPCがあることを確認してください。" +
		"含まれない場合は購読せず、get_propertyを定期的に呼び出して変化を調べてください。" +
		"不要な通知を避けるため、ip・eoj・epcを指定し、特定の値だけが必要ならedtも指定してください。",
	Delivery: []string{"poll"},
	InputSchema: map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"ip":  stringProperty("機器のIPアドレス。例: 192.168.1.100"),
			"eoj": stringProperty("対象オブジェクトのEOJコード(4〜6桁16進)。例: 0130 または 013001"),
			"epc": stringProperty("プロパティコード(2桁16進)。例: 80(動作状態)"),
			"edt": stringProperty("この値になった通知だけを受け取る(hex文字列)。例: 30(EPC 80のON)"),
		},
	},
	PayloadSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ip":         stringProperty("機器のIPアドレス"),
			"eoj":        stringProperty("通知元オブジェクトのEOJコード(6桁16進)"),
			"class_name": stringProperty("機器クラス名"),
			"epc":        stringProperty("プロパティコード(2桁16進)"),
			"epc_name":   stringProperty("プロパティ名"),
			"edt_hex":    stringProperty("プロパティ値(hex文字列)"),
			"state":      stringProperty("プロパティ値が表す状態の名前"),
		},
		"required": []string{"ip", "eoj", "epc", "edt_hex"},
	},
}

// registerEvents adds the MCP Events methods to s.
func registerEvents(s *mcp.Server) {
	hub := newEventHub()
	must := func(err error) {
		if err != nil {
			panic(fmt.Sprintf("tools: register events: %v", err))
		}
	}
	must(mcp.AddReceivingCustomMethod(s, "events/list", listEvents))
	must(mcp.AddReceivingCustomMethod(s, "events/poll", func(ctx context.Context, _ *mcp.ServerSession, params *pollEventsParams) (*pollEventsResult, error) {
		return hub.poll(ctx, params)
	}))
}

func listEvents(context.Context, *mcp.ServerSession, *listEventsParams) (*listEventsResult, error) {
	return &listEventsResult{ResultType: resultTypeComplete, Events: []eventType{propertyAnnounced}}, nil
}

// announcement is one property of a received INF frame.
type announcement struct {
	seq  uint64
	time time.Time
	ip   net.IP
	eoj  uint32
	epc  byte
	edt  []byte
}

// eventFilter holds the subscription arguments. Nil fields match anything.
type eventFilter struct {
	ip  net.IP
	eoj *uint32
	epc *byte
	edt []byte
}

func (f eventFilter) match(a announcement) bool {
	return (f.ip == nil || f.ip.Equal(a.ip)) &&
		(f.eoj == nil || *f.eoj == a.eoj) &&
		(f.epc == nil || *f.epc == a.epc) &&
		(f.edt == nil || bytes.Equal(f.edt, a.edt))
}

func invalidParams(format string, args ...any) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf(format, args...)}
}

func parseEventFilter(raw json.RawMessage) (eventFilter, error) {
	var f eventFilter
	if len(raw) == 0 {
		return f, nil
	}
	var args struct {
		IP  *string `json:"ip"`
		EOJ *string `json:"eoj"`
		EPC *string `json:"epc"`
		EDT *string `json:"edt"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return f, invalidParams("argumentsの形式が正しくありません: %v", err)
	}
	if args.IP != nil {
		if f.ip = net.ParseIP(*args.IP); f.ip == nil {
			return f, invalidParams("IPアドレスの形式が正しくありません: %s", *args.IP)
		}
	}
	if args.EOJ != nil {
		eoj, err := echonet.ParseEOJHex(*args.EOJ)
		if err != nil {
			return f, invalidParams("EOJの形式が正しくありません: %s", *args.EOJ)
		}
		f.eoj = &eoj
	}
	if args.EPC != nil {
		epc, err := parseHexByte(*args.EPC)
		if err != nil {
			return f, invalidParams("EPCの形式が正しくありません: %s", *args.EPC)
		}
		f.epc = &epc
	}
	if args.EDT != nil {
		edt, err := parseHexBytes(*args.EDT)
		if err != nil || len(edt) == 0 {
			return f, invalidParams("EDTの形式が正しくありません: %s", *args.EDT)
		}
		f.edt = edt
	}
	return f, nil
}

// eventHub receives INF frames while clients are polling and buffers them.
//
// Binding UDP port 3610 keeps other processes on the host from talking to
// ECHONET Lite devices, so the hub listens only from the first poll until
// eventIdleTimeout after the last one.
type eventHub struct {
	// Replaced in tests.
	listen          func(onINF func(ip string, f *echonet.Frame)) (io.Closer, error)
	announcementMap func(ctx context.Context, ip string, eoj uint32) ([]byte, error)
	idleTimeout     time.Duration

	// lifecycle guards the listener. It is separate from mu because closing
	// the listener waits for a request in progress, whose response can only
	// arrive while receiveINF is free to take mu.
	lifecycle sync.Mutex
	listener  io.Closer
	idleTimer *time.Timer
	lastPoll  time.Time

	mu sync.Mutex
	// epoch identifies a listening period. Notifications between two periods
	// are lost, so a cursor of an earlier one is reported as truncated.
	epoch  string
	seq    uint64 // of the newest announcement
	buffer []announcement
}

func newEventHub() *eventHub {
	return &eventHub{
		listen: func(onINF func(ip string, f *echonet.Frame)) (io.Closer, error) {
			l, err := echonet.Listen(onINF)
			if err != nil {
				return nil, err // not l: a nil *Listener is a non-nil io.Closer
			}
			return l, nil
		},
		announcementMap: func(ctx context.Context, ip string, eoj uint32) ([]byte, error) {
			edt, err := echonet.GetProperty(ctx, ip, eoj, announcementMapEPC, announcementMapTimeout)
			if err != nil {
				return nil, err
			}
			return echonet.ParsePropertyMap(edt)
		},
		idleTimeout: eventIdleTimeout,
	}
}

// ensureListening starts listening if needed and postpones the idle stop.
func (h *eventHub) ensureListening() error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()

	if h.listener == nil {
		h.mu.Lock()
		h.epoch, h.seq, h.buffer = newEpoch(), 0, nil
		h.mu.Unlock()
		l, err := h.listen(h.receiveINF)
		if err != nil {
			return &jsonrpc.Error{
				Code:    codeResourceExhausted,
				Message: fmt.Sprintf("プロパティ値通知の受信を開始できません(UDPポート%dを他のプロセスが使用していないか確認してください): %v", echonet.UDPPort, err),
				Data:    json.RawMessage(`{"limit":"udp_port"}`),
			}
		}
		h.listener = l
	}
	h.lastPoll = time.Now()
	if h.idleTimer == nil {
		h.idleTimer = time.AfterFunc(h.idleTimeout, h.stopIfIdle)
	} else {
		h.idleTimer.Reset(h.idleTimeout)
	}
	return nil
}

func newEpoch() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

func (h *eventHub) stopIfIdle() {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	// A poll may have come in between the timer firing and taking the lock.
	// It has reset the timer, so this runs again.
	if h.listener == nil || time.Since(h.lastPoll) < h.idleTimeout {
		return
	}
	_ = h.listener.Close()
	h.listener = nil
}

// receiveINF buffers each property of an INF frame as one announcement.
func (h *eventHub) receiveINF(ip string, f *echonet.Frame) {
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range f.Props {
		h.seq++
		h.buffer = append(h.buffer, announcement{seq: h.seq, time: now, ip: net.ParseIP(ip), eoj: f.SEOJ, epc: p.EPC, edt: p.EDT})
	}
	if n := len(h.buffer) - eventBufferSize; n > 0 {
		h.buffer = slices.Delete(h.buffer, 0, n)
	}
}

func (h *eventHub) poll(ctx context.Context, params *pollEventsParams) (*pollEventsResult, error) {
	if params == nil || params.Name != propertyAnnouncedEvent {
		name := ""
		if params != nil {
			name = params.Name
		}
		return nil, &jsonrpc.Error{Code: codeEventNotFound, Message: fmt.Sprintf("イベントが見つかりません: %s", name), Data: json.RawMessage(`{"kind":"event"}`)}
	}
	filter, err := parseEventFilter(params.Arguments)
	if err != nil {
		return nil, err
	}
	limit := defaultMaxEvents
	if params.MaxEvents != nil {
		if *params.MaxEvents <= 0 {
			return nil, invalidParams("maxEventsは1以上で指定してください: %d", *params.MaxEvents)
		}
		limit = min(*params.MaxEvents, maxMaxEvents)
	}
	if params.MaxAgeMs != nil && *params.MaxAgeMs < 0 {
		return nil, invalidParams("maxAgeMsは0以上で指定してください: %d", *params.MaxAgeMs)
	}

	if params.Cursor == nil {
		if err := h.checkAnnounced(ctx, filter); err != nil {
			return nil, err
		}
	}
	if err := h.ensureListening(); err != nil {
		return nil, err
	}
	return h.collect(filter, params.Cursor, params.MaxAgeMs, limit), nil
}

// checkAnnounced rejects a subscription to a property the device says it does
// not announce, since it would never deliver anything. When the device cannot
// tell, the subscription is allowed.
func (h *eventHub) checkAnnounced(ctx context.Context, f eventFilter) error {
	if f.ip == nil || f.eoj == nil || f.epc == nil {
		return nil
	}
	epcs, err := h.announcementMap(ctx, f.ip.String(), *f.eoj)
	if err != nil || slices.Contains(epcs, *f.epc) {
		return nil
	}
	return invalidParams("機器 %s (EOJ %s) はEPC %s の変化を通知しません(EPC 9Dに含まれるのは %s)。購読の代わりに、get_propertyを定期的に呼び出して変化を調べてください。",
		f.ip, formatEOJ(*f.eoj), formatEPC(*f.epc), strings.Join(formatEPCs(epcs), ", "))
}

// collect returns the buffered announcements after cursor that match filter.
func (h *eventHub) collect(filter eventFilter, cursor *string, maxAgeMs *int64, limit int) *pollEventsResult {
	h.mu.Lock()
	defer h.mu.Unlock()

	res := &pollEventsResult{
		ResultType: resultTypeComplete,
		Events:     []eventOccurrence{},
		NextPollMs: eventPollInterval.Milliseconds(),
	}
	if cursor == nil { // start from now
		res.Cursor = h.cursor(h.seq)
		return res
	}
	pos, ok := h.parseCursor(*cursor)
	if !ok {
		res.Cursor, res.Truncated = h.cursor(h.seq), true
		return res
	}

	oldest := h.seq - uint64(len(h.buffer)) // position before the oldest entry
	start := max(pos, oldest)
	pending := h.buffer[start-oldest:]
	if maxAgeMs != nil {
		floor := time.Now().Add(-time.Duration(*maxAgeMs) * time.Millisecond)
		for len(pending) > 0 && pending[0].time.Before(floor) {
			start = pending[0].seq
			pending = pending[1:]
		}
	}
	if start > pos {
		// Report the gap first; the next poll continues from the new position.
		res.Cursor, res.Truncated = h.cursor(start), true
		res.HasMore = slices.ContainsFunc(pending, filter.match)
		return res
	}

	for _, a := range pending {
		if !filter.match(a) {
			start = a.seq
			continue
		}
		if len(res.Events) == limit {
			res.HasMore = true
			break
		}
		res.Events = append(res.Events, h.occurrence(a))
		start = a.seq
	}
	res.Cursor = h.cursor(start)
	return res
}

// cursor formats the position after announcement seq.
func (h *eventHub) cursor(seq uint64) string {
	return h.epoch + "-" + strconv.FormatUint(seq, 10)
}

func (h *eventHub) parseCursor(s string) (uint64, bool) {
	epoch, num, ok := strings.Cut(s, "-")
	if !ok || epoch != h.epoch {
		return 0, false
	}
	seq, err := strconv.ParseUint(num, 10, 64)
	return seq, err == nil && seq <= h.seq
}

func (h *eventHub) occurrence(a announcement) eventOccurrence {
	eojHex := formatEOJ(a.eoj)
	data := announcedPropertyOut{
		IP:     a.ip.String(),
		EOJ:    eojHex,
		EPC:    formatEPC(a.epc),
		EDTHex: hexJoin(a.edt),
	}
	if cls, ok := findClass(eojHex[:4]); ok {
		data.ClassName = cls.NameJP
		if def, ok := findEPC(cls, a.epc); ok {
			data.EPCName = def.NameJP
			data.State = def.States[strings.ToUpper(hex.EncodeToString(a.edt))]
		}
	}
	return eventOccurrence{
		EventID:   h.cursor(a.seq),
		Name:      propertyAnnouncedEvent,
		Timestamp: a.time.UTC().Format(time.RFC3339Nano),
		Data:      data,
	}
}
