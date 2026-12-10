package localipc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"time"
)

const (
	ProtocolMajor     = 1
	ProtocolMinor     = 7
	TurnSelection     = "turn_selection"
	TurnRules         = "turn_rules"
	TurnDeadline      = "turn_deadline"
	HumanInteractions = "human_interactions"
	LatestRoot        = "latest_root"
	RootView          = "root_view"
	ListRoots         = "list_roots"
	RootHistory       = "root_history"
	frameTimeout      = 5 * time.Second
	maxControlReplies = 32
)

var errSlowClient = errors.New("localipc: connection send queue is full")

type Hello struct {
	Major        uint32   `json:"major"`
	Minor        uint32   `json:"minor"`
	Capabilities []string `json:"capabilities"`
}

type HelloAck struct {
	Major        uint32   `json:"major"`
	Minor        uint32   `json:"minor"`
	Capabilities []string `json:"capabilities"`
	InstanceID   string   `json:"instance_id"`
}

func (h HelloAck) supportsTurnSelection() bool {
	return h.Minor >= 1 && slices.Contains(h.Capabilities, TurnSelection)
}

func (h HelloAck) supportsTurnRules() bool {
	return h.Minor >= 2 && slices.Contains(h.Capabilities, TurnRules)
}

func (h HelloAck) supportsTurnDeadline() bool {
	return h.Minor >= 3 && slices.Contains(h.Capabilities, TurnDeadline)
}

func (h HelloAck) supportsHumanInteractions() bool {
	return h.Minor >= 4 && slices.Contains(h.Capabilities, HumanInteractions)
}

func (h HelloAck) supportsTurnHandoff() bool {
	return h.Minor >= 5 && slices.Contains(h.Capabilities, TurnHandoff)
}

func (h HelloAck) supportsLatestRoot() bool {
	return h.Minor >= 6 && slices.Contains(h.Capabilities, LatestRoot)
}

func (h HelloAck) supportsRootView() bool {
	return h.Minor >= 7 && slices.Contains(h.Capabilities, RootView)
}

func (h HelloAck) supportsListRoots() bool {
	return h.Minor >= 7 && slices.Contains(h.Capabilities, ListRoots)
}

func (h HelloAck) supportsRootHistory() bool {
	return h.Minor >= 7 && slices.Contains(h.Capabilities, RootHistory)
}

func (Hello) frameKind() string    { return "hello" }
func (HelloAck) frameKind() string { return "hello_ack" }

func decodeHello(o object) (Frame, error) {
	var h Hello
	if err := o.decode(map[string]any{
		"major": &h.Major, "minor": &h.Minor, "capabilities": &h.Capabilities,
	}, nil); err != nil {
		return nil, err
	}
	if err := normalizeWireCapabilities(h.Capabilities); err != nil {
		return nil, err
	}
	return h, nil
}

func decodeHelloAck(o object) (Frame, error) {
	var h HelloAck
	if err := o.decode(map[string]any{
		"major": &h.Major, "minor": &h.Minor, "capabilities": &h.Capabilities, "instance_id": &h.InstanceID,
	}, nil); err != nil {
		return nil, err
	}
	if err := checkInstanceID(h.InstanceID); err != nil {
		return nil, err
	}
	if err := normalizeWireCapabilities(h.Capabilities); err != nil {
		return nil, err
	}
	return h, nil
}

func validateCapabilities(names []string) error {
	for _, name := range names {
		if len(name) > 64 || !tokenPattern.MatchString(name) {
			return errors.New("localipc: invalid capability")
		}
	}
	return nil
}

func sortedCapabilities(names []string) []string {
	list := append([]string{}, names...)
	slices.Sort(list)
	return slices.Compact(list)
}

func normalizeWireCapabilities(names []string) error {
	if err := validateCapabilities(names); err != nil {
		return err
	}
	slices.Sort(names)
	for i := 1; i < len(names); i++ {
		if names[i-1] == names[i] {
			return errors.New("localipc: duplicate capability")
		}
	}
	return nil
}

func checkInstanceID(id string) error {
	if !hexIDPattern.MatchString(id) {
		return errors.New("localipc: invalid instance_id")
	}
	return nil
}

func intersectCapabilities(sorted, offered []string) []string {
	offers := make(map[string]struct{}, len(offered))
	for _, name := range offered {
		offers[name] = struct{}{}
	}
	common := []string{}
	for _, name := range sorted {
		if _, ok := offers[name]; ok {
			common = append(common, name)
		}
	}
	return common
}

// Server owns one Core instance's write receipts and committed tree views.
// Serve can be called concurrently with other connections, Seed and Publish.
type Server struct {
	instanceID   string
	capabilities []string
	host         Host
	rules        turnRulesHost
	interactions interactionHost
	handoffs     handoffHost
	latestRoot   latestRootHost
	rootView     rootViewHost
	listRoots    listRootsHost
	rootHistory  rootHistoryHost
	now          func() time.Time

	writeMu sync.Mutex
	writes  map[string]*receipt
	trees   sync.Map // tree ID -> *tree
}

func NewServer(instanceID string, capabilities []string, host Host) (*Server, error) {
	if err := checkInstanceID(instanceID); err != nil {
		return nil, err
	}
	if host == nil {
		return nil, errors.New("localipc: a command host is required")
	}
	if err := validateCapabilities(capabilities); err != nil {
		return nil, err
	}
	capabilities = sortedCapabilities(capabilities)
	rules, hasRules := host.(turnRulesHost)
	if slices.Contains(capabilities, TurnRules) && !hasRules {
		return nil, errors.New("localipc: turn_rules requires a rules query host")
	}
	interactions, hasInteractions := host.(interactionHost)
	if slices.Contains(capabilities, HumanInteractions) && !hasInteractions {
		return nil, errors.New("localipc: human_interactions requires an interaction query host")
	}
	handoffs, hasHandoffs := host.(handoffHost)
	if slices.Contains(capabilities, TurnHandoff) && !hasHandoffs {
		return nil, errors.New("localipc: turn_handoff requires a handoff query host")
	}
	latestRoot, hasLatestRoot := host.(latestRootHost)
	if slices.Contains(capabilities, LatestRoot) && !hasLatestRoot {
		return nil, errors.New("localipc: latest_root requires a root query host")
	}
	rootView, hasRootView := host.(rootViewHost)
	if slices.Contains(capabilities, RootView) && !hasRootView {
		return nil, errors.New("localipc: root_view requires a root view query host")
	}
	listRoots, hasListRoots := host.(listRootsHost)
	if slices.Contains(capabilities, ListRoots) && !hasListRoots {
		return nil, errors.New("localipc: list_roots requires a root list query host")
	}
	rootHistory, hasRootHistory := host.(rootHistoryHost)
	if slices.Contains(capabilities, RootHistory) && !hasRootHistory {
		return nil, errors.New("localipc: root_history requires a root history query host")
	}
	// The host's advertised set must fit even when the peer offers all of it.
	if _, err := EncodeFrame(HelloAck{
		Major: ProtocolMajor, Minor: ProtocolMinor, Capabilities: capabilities, InstanceID: instanceID,
	}); err != nil {
		return nil, err
	}
	return &Server{
		instanceID: instanceID, capabilities: capabilities, host: host, rules: rules, interactions: interactions,
		handoffs: handoffs, latestRoot: latestRoot, rootView: rootView, listRoots: listRoots, rootHistory: rootHistory, now: time.Now,
		writes: make(map[string]*receipt),
	}, nil
}

type frameConn struct {
	net.Conn
	now func() time.Time
}

func (c frameConn) readHandshake(deadline time.Time) (Frame, error) {
	if err := c.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	return ReadFrame(c.Conn)
}

func (c frameConn) readReady(decode func([]byte) (Frame, error)) (Frame, error) {
	if err := c.SetReadDeadline(time.Time{}); err != nil {
		return nil, err
	}
	var header [frameHeaderSize]byte
	if _, err := io.ReadFull(c.Conn, header[:1]); err != nil {
		return nil, err
	}
	if err := c.SetReadDeadline(c.now().Add(frameTimeout)); err != nil {
		return nil, partialFrameError(err)
	}
	if _, err := io.ReadFull(c.Conn, header[1:]); err != nil {
		return nil, partialFrameError(err)
	}
	return readBody(c.Conn, header, decode)
}

func (c frameConn) write(raw []byte, handshakeDeadline time.Time) error {
	deadline := c.now().Add(frameTimeout)
	if !handshakeDeadline.IsZero() && handshakeDeadline.Before(deadline) {
		deadline = handshakeDeadline
	}
	if err := c.SetWriteDeadline(deadline); err != nil {
		return err
	}
	return writeBytes(c.Conn, raw)
}

// Serve takes ownership of conn. The first frame must be hello. Ready begins
// after the complete hello_ack has been written and ends when conn is closed.
func (s *Server) Serve(conn net.Conn) error {
	wire := frameConn{Conn: conn, now: s.now}
	ack, err := s.handshake(wire)
	if err != nil {
		_ = conn.Close()
		return err
	}
	c := &serverConn{
		server: s, wire: wire, selection: ack.supportsTurnSelection(), rules: ack.supportsTurnRules(),
		deadline: ack.supportsTurnDeadline(), interactions: ack.supportsHumanInteractions(), handoff: ack.supportsTurnHandoff(),
		latestRoot: ack.supportsLatestRoot(), rootView: ack.supportsRootView(), listRoots: ack.supportsListRoots(),
		rootHistory:   ack.supportsRootHistory(),
		subscriptions: make(map[string]*tree), requests: make(map[string]localReceipt),
		wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
	return c.serveReady()
}

func (s *Server) handshake(wire frameConn) (HelloAck, error) {
	deadline := wire.now().Add(frameTimeout)
	frame, err := wire.readHandshake(deadline)
	if err != nil {
		return HelloAck{}, err
	}
	hello, ok := frame.(Hello)
	switch {
	case !ok:
		return HelloAck{}, failHandshake(wire, deadline, Error{Code: "protocol_error"})
	case hello.Major != ProtocolMajor:
		major := uint32(ProtocolMajor)
		return HelloAck{}, failHandshake(wire, deadline, Error{Code: "version_mismatch", SupportedMajor: &major})
	default:
		ack := HelloAck{
			Major: ProtocolMajor, Minor: min(hello.Minor, ProtocolMinor),
			Capabilities: intersectCapabilities(s.capabilities, hello.Capabilities),
			InstanceID:   s.instanceID,
		}
		ack.Capabilities = slices.DeleteFunc(ack.Capabilities, func(name string) bool {
			return name == TurnSelection && ack.Minor < 1 || name == TurnRules && ack.Minor < 2 ||
				name == TurnDeadline && ack.Minor < 3 || name == HumanInteractions && ack.Minor < 4 ||
				name == TurnHandoff && ack.Minor < 5 || name == LatestRoot && ack.Minor < 6 ||
				(name == RootView || name == ListRoots || name == RootHistory) && ack.Minor < 7
		})
		return ack, wire.write(fixedFrame(ack), deadline)
	}
}

func failHandshake(wire frameConn, deadline time.Time, problem Error) error {
	if err := wire.write(fixedFrame(problem), deadline); err != nil {
		return err
	}
	return problem
}

type localReceipt struct {
	signature requestSignature
	reply     []byte
}

type outbound struct {
	reply    []byte
	id       string
	prefix   []routedFrame
	live     routedFrame
	terminal bool
}

type serverConn struct {
	server       *Server
	wire         frameConn
	selection    bool
	rules        bool
	deadline     bool
	interactions bool
	handoff      bool
	latestRoot   bool
	rootView     bool
	listRoots    bool
	rootHistory  bool

	// Only the reader changes the connection's subscription and request maps.
	subscriptions map[string]*tree
	requests      map[string]localReceipt

	// The outbox lock never covers a socket operation. Closing done lets the
	// transport closer interrupt a blocked writer or reader independently.
	mu         sync.Mutex
	queue      []outbound
	controls   int
	liveFrames int
	liveBytes  int
	wake       chan struct{}
	done       chan struct{}
	rejecting  bool
	endErr     error // set before done closes
}

func (c *serverConn) serveReady() error {
	ctx, cancel := context.WithCancel(context.Background())
	transportClosed := make(chan struct{})
	go func() {
		<-c.done
		cancel()
		_ = c.wire.Close()
		close(transportClosed)
	}()
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		c.writeLoop()
	}()
	for {
		frame, err := c.wire.readReady(decodeServerFrame)
		if err != nil {
			c.stop(err)
			break
		}
		req, ok := frame.(Request)
		if !ok {
			c.reject()
			break
		}
		select {
		case <-c.done:
		default:
			if err := c.dispatch(ctx, req); err == nil {
				continue
			}
			c.reject()
		}
		break
	}
	<-transportClosed
	for id := range c.subscriptions {
		c.unsubscribe(id)
	}
	<-writerDone
	return c.endErr
}

func (c *serverConn) dispatch(ctx context.Context, req Request) error {
	if req.Method == TurnRules && c.rules {
		params, err := decodeTurnRulesParams(req.Params.(object))
		if err != nil {
			return err
		}
		req.Params = params
	}
	if req.InstanceID != c.server.instanceID {
		c.reply(errorReply(req.RequestID, "instance_changed"))
		return nil
	}
	if interactionMethod(req.Method) && !c.interactions {
		c.reply(errorReply(req.RequestID, "unsupported_command"))
		return nil
	}
	raw, deferred := req.Params.(object)
	if handoffQuery(req.Method) || req.Method == methodStartTurn && deferred {
		if !c.handoff || req.Method == PrepareHandoff && !c.selection {
			c.reply(errorReply(req.RequestID, "unsupported_command"))
			return nil
		}
		params, err := decodeParams(req.Method, raw, nil)
		if err != nil {
			return err
		}
		req.Params = params
	}
	switch req.Method {
	case methodPing:
		c.reply(fixedFrame(Result{RequestID: req.RequestID, Value: Empty{}}))
	case methodStatus:
		c.readCommand(req.RequestID, func() (any, error) { return c.server.host.Status(req.Params.(RunParams)) })
	case LatestRoot:
		if !c.latestRoot {
			c.reply(errorReply(req.RequestID, "unsupported_command"))
			return nil
		}
		o, err := parseObject(req.Params.(json.RawMessage))
		if err != nil {
			return err
		}
		params, err := decodeLatestRootParams(o)
		if err == errInvalidWorkspace {
			c.reply(errorReply(req.RequestID, string(errInvalidWorkspace)))
			return nil
		}
		if err != nil {
			return err
		}
		c.readCommand(req.RequestID, func() (any, error) {
			return c.server.latestRoot.LatestRootID(context.Background(), params)
		})
	case RootView:
		if !c.rootView {
			c.reply(errorReply(req.RequestID, "unsupported_command"))
			return nil
		}
		o, err := parseObject(req.Params.(json.RawMessage))
		if err != nil {
			return err
		}
		params, err := decodeRootViewParams(o)
		if err != nil {
			return err
		}
		c.readCommand(req.RequestID, func() (any, error) {
			result, err := c.server.rootView.RootView(params)
			if err == nil && result.RootView.TreeID != params.TreeID {
				return nil, CommandError("invalid_result")
			}
			return result, err
		})
	case ListRoots:
		if !c.listRoots {
			c.reply(errorReply(req.RequestID, "unsupported_command"))
			return nil
		}
		o, err := parseObject(req.Params.(json.RawMessage))
		if err != nil {
			return err
		}
		params, err := decodeListRootsParams(o)
		if err != nil {
			return err
		}
		c.readCommand(req.RequestID, func() (any, error) {
			return c.server.listRoots.ListRoots(context.Background(), params)
		})
	case RootHistory:
		if !c.rootHistory {
			c.reply(errorReply(req.RequestID, "unsupported_command"))
			return nil
		}
		o, err := parseObject(req.Params.(json.RawMessage))
		if err != nil {
			return err
		}
		params, err := decodeRootHistoryParams(o)
		if err != nil {
			return err
		}
		c.readCommand(req.RequestID, func() (any, error) {
			result, err := c.server.rootHistory.RootHistory(ctx, params)
			page := result.RootHistory
			if err == nil && (page.TreeID != params.TreeID || page.HeadSeq != params.HeadSeq || page.RunID != params.RunID) {
				return nil, CommandError("invalid_result")
			}
			return result, err
		})
	case TurnRules:
		if !c.rules {
			c.reply(errorReply(req.RequestID, "unsupported_command"))
			return nil
		}
		c.readCommand(req.RequestID, func() (any, error) { return c.server.rules.TurnRules(req.Params.(TurnRulesParams)) })
	case GetInteraction:
		params, err := decodeInteractionParams(req.Params.(object))
		if err != nil {
			return err
		}
		c.readCommand(req.RequestID, func() (any, error) { return c.server.interactions.GetInteraction(params) })
	case PrepareHandoff:
		c.readCommand(req.RequestID, func() (any, error) {
			return c.server.handoffs.PrepareHandoff(req.Params.(PrepareHandoffParams))
		})
	case GetTurnHandoff:
		c.readCommand(req.RequestID, func() (any, error) {
			return c.server.handoffs.GetTurnHandoff(req.Params.(RunParams))
		})
	case methodStartTurn, methodCancelRun, methodApproval, methodQuestion:
		if p, ok := req.Params.(StartTurnParams); ok && (p.hasSelection() && !c.selection || p.TimeoutMS != nil && !c.deadline) {
			c.reply(errorReply(req.RequestID, "unsupported_command"))
			return nil
		}
		if interactionMethod(req.Method) {
			params, err := decodeParams(req.Method, req.Params.(object), nil)
			if err != nil {
				return err
			}
			req.Params = params
		}
		r, code := c.server.registerWrite(req)
		if code != "" {
			c.reply(errorReply(req.RequestID, code))
			return nil
		}
		c.waitReply(r)
	case methodSubscribe, methodUnsubscribe:
		c.dispatchSubscription(req)
	default:
		c.reply(errorReply(req.RequestID, "unsupported_command"))
	}
	return nil
}

func (c *serverConn) readCommand(id string, run func() (any, error)) {
	r := &receipt{done: make(chan struct{})}
	if c.waitReply(r) {
		go func() {
			value, err := run()
			r.bytes, r.detailedBytes = encodeReply(id, value, err, MaxPayloadBytes+frameHeaderSize)
			close(r.done)
		}()
	}
}

func (c *serverConn) dispatchSubscription(req Request) {
	key := signature(req)
	if r, ok := c.requests[req.RequestID]; ok {
		if r.signature != key {
			c.reply(errorReply(req.RequestID, "request_id_conflict"))
		} else {
			c.reply(r.reply)
		}
		return
	}

	var reply []byte
	switch params := req.Params.(type) {
	case SubscribeParams:
		reply = c.subscribe(req.RequestID, params)
	case UnsubscribeParams:
		c.unsubscribe(params.SubscriptionID)
		reply = c.reply(fixedFrame(Result{RequestID: req.RequestID, Value: Empty{}}))
	}
	c.requests[req.RequestID] = localReceipt{signature: key, reply: reply}
}

func (c *serverConn) reply(raw []byte) []byte {
	c.enqueueControl(outbound{reply: raw})
	return raw
}

func (c *serverConn) enqueueControl(job outbound) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.reserveControlLocked() {
		return false
	}
	c.pushLocked(job)
	return true
}

func (c *serverConn) reserveControlLocked() bool {
	if c.endErr != nil || c.rejecting {
		return false
	}
	if c.controls == maxControlReplies {
		c.stopLocked(errSlowClient)
		return false
	}
	c.controls++
	return true
}

// Wait in a connection-scoped slot so the socket reader can detect a lost
// peer, even if the host is still executing the shared command.
func (c *serverConn) waitReply(r *receipt) bool {
	c.mu.Lock()
	reserved := c.reserveControlLocked()
	c.mu.Unlock()
	if !reserved {
		return false
	}
	select {
	case <-r.done:
		c.enqueueReserved(r)
	default:
		go func() {
			select {
			case <-r.done:
				c.enqueueReserved(r)
			case <-c.done:
			}
		}()
	}
	return true
}

func (c *serverConn) enqueueReserved(r *receipt) {
	raw := r.bytes
	if c.rules && len(r.detailedBytes) != 0 {
		raw = r.detailedBytes
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.endErr == nil && !c.rejecting {
		c.pushLocked(outbound{reply: raw})
	}
}

func (c *serverConn) enqueueLive(id string, frame routedFrame) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.endErr != nil || c.rejecting {
		return false
	}
	size := frame.size(id)
	if c.liveFrames == maxLiveFrames || c.liveBytes+size > maxLiveBytes {
		c.stopLocked(errSlowClient)
		return false
	}
	c.liveFrames++
	c.liveBytes += size
	c.pushLocked(outbound{id: id, live: frame})
	return true
}

func (c *serverConn) pushLocked(job outbound) {
	c.queue = append(c.queue, job)
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *serverConn) stop(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopLocked(err)
}

func (c *serverConn) stopLocked(err error) {
	if c.endErr == nil {
		c.endErr = err
		c.queue = nil
		close(c.done)
	}
}

func (c *serverConn) reject() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.endErr == nil {
		c.rejecting = true
		c.queue = nil
		c.pushLocked(outbound{reply: errorReply("", "protocol_error"), terminal: true})
	}
}

func (c *serverConn) next() (outbound, bool) {
	for {
		c.mu.Lock()
		if len(c.queue) != 0 {
			job := c.queue[0]
			c.queue[0] = outbound{}
			c.queue = c.queue[1:]
			if job.live.tail != nil {
				c.liveFrames--
				c.liveBytes -= job.live.size(job.id)
			} else if !job.terminal {
				c.controls--
			}
			c.mu.Unlock()
			return job, true
		}
		c.mu.Unlock()

		select {
		case <-c.done:
			return outbound{}, false
		case <-c.wake:
		}
	}
}

func (c *serverConn) isSending() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.endErr == nil && !c.rejecting
}

func (c *serverConn) writeLoop() {
	for {
		job, ok := c.next()
		if !ok {
			return
		}
		if !job.terminal && !c.isSending() {
			continue
		}
		if err := c.writeOutbound(job); err != nil {
			c.stop(err)
			return
		}
		if job.terminal {
			c.stop(Error{Code: "protocol_error"})
			return
		}
	}
}

func (c *serverConn) writeOutbound(job outbound) error {
	if job.live.tail != nil {
		return c.wire.write(job.live.bytes(job.id), time.Time{})
	}
	if err := c.wire.write(job.reply, time.Time{}); err != nil {
		return err
	}
	for _, frame := range job.prefix {
		if !c.isSending() {
			break
		}
		if err := c.wire.write(frame.bytes(job.id), time.Time{}); err != nil {
			return err
		}
	}
	return nil
}

// Client owns an already-connected, handshaken stream. Send and Read may run
// at the same time. Use one reader to dispatch subscription frames to Cursor.
type Client struct {
	wire    frameConn
	ack     HelloAck
	writeMu sync.Mutex
}

func NewClient(conn net.Conn, hello Hello) (_ *Client, err error) {
	wire := frameConn{Conn: conn, now: time.Now}
	deadline := wire.now().Add(frameTimeout)
	defer func() {
		if err != nil {
			_ = conn.Close()
		}
	}()
	raw, err := EncodeFrame(hello)
	if err != nil {
		return nil, err
	}
	if err := wire.write(raw, deadline); err != nil {
		return nil, err
	}
	frame, err := wire.readHandshake(deadline)
	if err != nil {
		return nil, err
	}
	switch f := frame.(type) {
	case Error:
		if f.RequestID == "" {
			switch {
			case f.Code == "protocol_error" && f.SupportedMajor == nil:
				return nil, f
			case f.Code == "version_mismatch" && f.SupportedMajor != nil &&
				*f.SupportedMajor > 0 && *f.SupportedMajor != hello.Major:
				return nil, f
			}
		}
	case HelloAck:
		if f.Major != ProtocolMajor || f.Major != hello.Major || f.Minor > min(hello.Minor, ProtocolMinor) ||
			!slices.Equal(f.Capabilities, intersectCapabilities(f.Capabilities, hello.Capabilities)) {
			return nil, Error{Code: "protocol_error"}
		}
		return &Client{wire: wire, ack: f}, nil
	}
	return nil, Error{Code: "protocol_error"}
}

func (c *Client) Negotiated() HelloAck {
	ack := c.ack
	ack.Capabilities = slices.Clone(ack.Capabilities)
	return ack
}

func (c *Client) Send(id, method string, params any) error {
	if method == LatestRoot && !c.ack.supportsLatestRoot() {
		return Error{RequestID: id, Code: "unsupported_command"}
	}
	if method == RootView && !c.ack.supportsRootView() {
		return Error{RequestID: id, Code: "unsupported_command"}
	}
	if method == ListRoots && !c.ack.supportsListRoots() {
		return Error{RequestID: id, Code: "unsupported_command"}
	}
	if method == RootHistory && !c.ack.supportsRootHistory() {
		return Error{RequestID: id, Code: "unsupported_command"}
	}
	if method == TurnRules && !c.ack.supportsTurnRules() {
		return Error{RequestID: id, Code: "unsupported_command"}
	}
	if interactionMethod(method) && !c.ack.supportsHumanInteractions() {
		return Error{RequestID: id, Code: "unsupported_command"}
	}
	if handoffQuery(method) && (!c.ack.supportsTurnHandoff() || method == PrepareHandoff && !c.ack.supportsTurnSelection()) {
		return Error{RequestID: id, Code: "unsupported_command"}
	}
	if method == methodStartTurn {
		if err := checkTypedRequestParams(params, func(p StartTurnParams) error {
			if p.hasSelection() && !c.ack.supportsTurnSelection() || p.TimeoutMS != nil && !c.ack.supportsTurnDeadline() ||
				p.Handoff != nil && !c.ack.supportsTurnHandoff() {
				return Error{RequestID: id, Code: "unsupported_command"}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	frame, err := EncodeFrame(Request{InstanceID: c.ack.InstanceID, RequestID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.wire.write(frame, time.Time{}); err != nil {
		_ = c.Close()
		return err
	}
	return nil
}

// LatestRoot sends a read-only query. Read returns its result or command error.
func (c *Client) LatestRoot(id string, params LatestRootParams) error {
	return c.Send(id, LatestRoot, params)
}

// RootView sends a read-only query. Read returns its result or command error.
func (c *Client) RootView(id string, params RootViewParams) error {
	return c.Send(id, RootView, params)
}

// ListRoots sends a read-only workspace query. Read returns its result or error.
func (c *Client) ListRoots(id string, params ListRootsParams) error {
	return c.Send(id, ListRoots, params)
}

// RootHistory sends a read-only page query. Read returns its result or error.
func (c *Client) RootHistory(id string, params RootHistoryParams) error {
	return c.Send(id, RootHistory, params)
}

func (c *Client) Subscribe(id, treeID string, afterSeq int64) (*Cursor, error) {
	cursor, err := NewCursor(id, treeID, afterSeq)
	if err != nil {
		return nil, err
	}
	if err := c.Send(id, methodSubscribe, SubscribeParams{TreeID: treeID, AfterSeq: afterSeq}); err != nil {
		return nil, err
	}
	return cursor, nil
}

func (c *Client) Read() (Frame, error) {
	frame, err := c.wire.readReady(decodeFrame)
	if err == nil {
		switch f := frame.(type) {
		case Result, Snapshot, Event:
			return frame, nil
		case Error:
			if f.RequestID != "" && f.SupportedMajor == nil && f.Code != "version_mismatch" {
				return f, nil
			}
		}
		err = Error{Code: "protocol_error"}
	}
	_ = c.Close()
	return nil, err
}

func (c *Client) Close() error { return c.wire.Close() }
