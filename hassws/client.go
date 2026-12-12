package hassws

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dansimau/hal/homeassistant"
	"github.com/dansimau/hal/logger"
	"github.com/gorilla/websocket"
)

const readTimeoutSeconds = 3

// eventChannelBufferSize is the buffer on each per-listener response channel. The
// read loop is the single sender, so the channel preserves message order (FIFO),
// and the large buffer absorbs event bursts so the reader keeps making progress
// even while a handler is busy (e.g. blocked on a synchronous CallService whose
// reply is delivered by this same read loop). If the buffer ever fills the reader
// backpressures, which could time out an in-flight service call, but this is
// self-healing (the call times out, the handler unblocks, the backlog drains) and
// needs a burst larger than this buffer within the call timeout to occur at all.
const eventChannelBufferSize = 8192

const (
	// defaultPingInterval is how often a heartbeat ping is sent to Home
	// Assistant to keep the connection active and prove it is still alive.
	defaultPingInterval = 30 * time.Second

	// writeTimeout bounds how long a single websocket write may block. Without
	// it, a half-open or blackholed connection could wedge a heartbeat write
	// (or any other write) indefinitely while holding writeMutex, preventing
	// reconnection and shutdown.
	writeTimeout = 10 * time.Second

	// readTimeoutPingMultiplier is how many ping intervals a quiet connection
	// may stay silent before the read deadline expires. Two gives a pong at
	// least one full interval to arrive before the connection is deemed stale.
	readTimeoutPingMultiplier = 2
)

// Connection states.
type connectionState int

const (
	stateDisconnected connectionState = iota
	stateConnecting
	stateConnected
)

var (
	ErrAuthInvalid        = errors.New("invalid access token")
	ErrNotConnected       = errors.New("websocket not connected")
	ErrReadTimeout        = errors.New("read timeout")
	ErrUnexpectedResponse = errors.New("unexpected response")
	ErrInvalidHost        = errors.New("invalid Home Assistant host")
)

type Client struct {
	cfg  ClientConfig
	conn *websocket.Conn

	// writeMutex serializes writes to the websocket. Gorilla does not support
	// concurrent writers, and the heartbeat goroutine writes concurrently with
	// service calls and subscriptions.
	writeMutex sync.Mutex

	msgID atomic.Int64

	// Each request has a unique ID and any response will have the same ID. To
	// provide a synchronous API, we store a channel for each request and stream
	// the response there.
	responses map[int]chan []byte
	mutex     sync.RWMutex

	// Connection state tracking
	state          atomic.Value // connectionState
	onDisconnected func()
}

type ClientConfig struct {
	Host  string
	Token string

	// InsecureSkipVerify disables TLS certificate verification for wss://
	// connections, e.g. for a self-signed certificate.
	InsecureSkipVerify bool

	// PingInterval is how often to send a heartbeat ping to Home Assistant.
	// Defaults to defaultPingInterval if zero.
	PingInterval time.Duration

	// ReadTimeout is how long to wait for any data before considering the
	// connection stale and reconnecting. When zero it defaults to twice
	// PingInterval so pong responses keep the deadline alive. Must be larger
	// than PingInterval, or a quiet connection would reconnect continuously.
	ReadTimeout time.Duration
}

func NewClient(config ClientConfig) *Client {
	if config.PingInterval == 0 {
		config.PingInterval = defaultPingInterval
	}

	// Derive the read timeout from the ping interval so a custom PingInterval
	// larger than the default read timeout does not cause continuous
	// reconnects on quiet connections.
	if config.ReadTimeout == 0 {
		config.ReadTimeout = readTimeoutPingMultiplier * config.PingInterval
	}

	// Guard against a misconfiguration where the read deadline would expire
	// before a heartbeat pong could arrive.
	if config.ReadTimeout <= config.PingInterval {
		logger.Warn("ReadTimeout must be larger than PingInterval; adjusting", "",
			"pingInterval", config.PingInterval, "readTimeout", config.ReadTimeout,
			"adjustedTo", readTimeoutPingMultiplier*config.PingInterval)

		config.ReadTimeout = readTimeoutPingMultiplier * config.PingInterval
	}

	c := &Client{
		cfg:       config,
		responses: make(map[int]chan []byte),
	}
	c.setState(stateDisconnected)

	return c
}

// SetOnDisconnected sets the callback to be called when the connection is lost.
func (c *Client) SetOnDisconnected(fn func()) {
	c.onDisconnected = fn
}

func (c *Client) Close() error {
	c.setState(stateDisconnected)

	// Closing a client that was never connected (or already shut down) is a
	// no-op rather than a nil-pointer panic.
	if c.conn == nil {
		return nil
	}

	return c.writeMessage(
		c.conn,
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, "bye"),
	)
}

// websocketURL builds the Home Assistant websocket API URL from the configured
// host. A bare host (e.g. "homeassistant:8123") connects over plain ws://. The
// host may include a scheme to select TLS: https:// and wss:// connect over
// wss://, http:// and ws:// over ws://.
func websocketURL(host string) (string, error) {
	if !strings.Contains(host, "://") {
		return fmt.Sprintf("ws://%s/api/websocket", host), nil
	}

	parsed, err := url.Parse(host)
	if err != nil {
		return "", fmt.Errorf("%w %q: %w", ErrInvalidHost, host, err)
	}

	switch parsed.Scheme {
	case "http", "ws":
		parsed.Scheme = "ws"
	case "https", "wss":
		parsed.Scheme = "wss"
	default:
		return "", fmt.Errorf("%w %q: unsupported scheme %q", ErrInvalidHost, host, parsed.Scheme)
	}

	if parsed.Host == "" {
		return "", fmt.Errorf("%w %q: missing hostname", ErrInvalidHost, host)
	}

	parsed.Path = strings.TrimSuffix(parsed.Path, "/") + "/api/websocket"

	return parsed.String(), nil
}

// newDialer returns a websocket dialer with the gorilla defaults, optionally
// skipping TLS certificate verification.
func newDialer(insecureSkipVerify bool) *websocket.Dialer {
	if !insecureSkipVerify {
		return websocket.DefaultDialer
	}

	dialer := *websocket.DefaultDialer
	dialer.TLSClientConfig = &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // Opt-in via config for self-signed certificates.
	}

	return &dialer
}

func (c *Client) Connect() error {
	c.setState(stateConnecting)

	logger.Info("Connecting", "", "host", c.cfg.Host)

	wsURL, err := websocketURL(c.cfg.Host)
	if err != nil {
		c.setState(stateDisconnected)

		return err
	}

	conn, _, err := newDialer(c.cfg.InsecureSkipVerify).Dial(wsURL, nil)
	if err != nil {
		c.setState(stateDisconnected)

		return err
	}

	logger.Debug("Connection established", "")

	c.conn = conn

	err = c.authenticate()
	if err != nil {
		c.setState(stateDisconnected)

		return err
	}

	c.setState(stateConnected)

	// done is closed when the listen loop for this connection exits. It is used
	// to stop the heartbeat goroutine so it does not outlive the connection.
	done := make(chan struct{})

	// Start listening for messages and sending heartbeat pings. Both capture
	// the current connection so they are unaffected by later reconnections
	// reassigning c.conn.
	go c.listen(conn, done)
	go c.heartbeat(conn, done)

	return nil
}

// SubscribeEvents subscribes to home assistant events.
func (c *Client) SubscribeEvents(eventType string, handler func(EventMessage)) error {
	msg := subscribeEventsRequest{
		ID:        c.nextMsgID(),
		Type:      MessageTypeSubscribeEvents,
		EventType: eventType,
	}

	reqBytes, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	responseChan, err := c.sendMessageStreamResponses(reqBytes)
	if err != nil {
		return err
	}

	// First message contains the initial response about the subscription
	resBytes, err := c.readMessageFromChannel(responseChan)
	if err != nil {
		close(responseChan)

		return err
	}

	var res subscribeEventsResponse

	err = json.Unmarshal(resBytes, &res)
	if err != nil {
		close(responseChan)

		return err
	}

	if !res.Success {
		close(responseChan)

		return fmt.Errorf("%w: %s", ErrUnexpectedResponse, resBytes)
	}

	// Consume events in order. A single consumer over a FIFO channel preserves
	// the order Home Assistant sent them.
	go func(ch chan []byte) {
		for b := range ch {
			var msg EventMessage

			err := json.Unmarshal(b, &msg)
			if err != nil {
				logger.Error("Error unmarshalling event message", "", "error", err)

				continue
			}

			handler(msg)
		}
	}(responseChan)

	logger.Info("Listening for state changes", "")

	return nil
}

// SubscribeEventsRaw subscribes to home assistant events and passes the raw
// JSON frame bytes to the handler instead of a parsed EventMessage. Useful
// when callers need the unmodified payload (e.g. to display unknown fields).
func (c *Client) SubscribeEventsRaw(eventType string, handler func([]byte)) error {
	msg := subscribeEventsRequest{
		ID:        c.nextMsgID(),
		Type:      MessageTypeSubscribeEvents,
		EventType: eventType,
	}

	reqBytes, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	responseChan, err := c.sendMessageStreamResponses(reqBytes)
	if err != nil {
		return err
	}

	resBytes, err := c.readMessageFromChannel(responseChan)
	if err != nil {
		close(responseChan)

		return err
	}

	var res subscribeEventsResponse

	err = json.Unmarshal(resBytes, &res)
	if err != nil {
		close(responseChan)

		return err
	}

	if !res.Success {
		close(responseChan)

		return fmt.Errorf("%w: %s", ErrUnexpectedResponse, resBytes)
	}

	// Consume events in order (single consumer over a FIFO channel).
	go func(ch chan []byte) {
		for b := range ch {
			handler(b)
		}
	}(responseChan)

	return nil
}

func (c *Client) CallService(msg CallServiceRequest) (CallServiceResponse, error) {
	if c.getState() != stateConnected {
		return CallServiceResponse{}, ErrNotConnected
	}

	reqBytes, err := json.Marshal(msg)
	if err != nil {
		return CallServiceResponse{}, err
	}

	resBytes, err := c.sendMessageWaitResponse(reqBytes)
	if err != nil {
		return CallServiceResponse{}, err
	}

	var resp CallServiceResponse

	err = json.Unmarshal(resBytes, &resp)
	if err != nil {
		return CallServiceResponse{}, err
	}

	if resp.Type == MessageTypeResult && !resp.Success {
		logger.Error("Call service failed", "", "err", resp.Error)
	}

	return resp, nil
}

func (c *Client) GetStates() ([]homeassistant.State, error) {
	if c.getState() != stateConnected {
		return nil, ErrNotConnected
	}

	msg := CommandMessage{
		ID:   c.nextMsgID(),
		Type: MessageTypeGetStates,
	}

	reqBytes, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}

	resBytes, err := c.sendMessageWaitResponse(reqBytes)
	if err != nil {
		return nil, err
	}

	var resp CommandResponse

	err = json.Unmarshal(resBytes, &resp)
	if err != nil {
		return nil, err
	}

	if !resp.Success {
		return nil, fmt.Errorf("%w: %s", ErrUnexpectedResponse, resp.Error)
	}

	var states []homeassistant.State

	err = json.Unmarshal(resp.Result, &states)
	if err != nil {
		return nil, err
	}

	return states, nil
}

// getState returns the current connection state.
func (c *Client) getState() connectionState {
	state, ok := c.state.Load().(connectionState)
	if !ok {
		return stateDisconnected
	}

	return state
}

// setState updates the connection state.
func (c *Client) setState(s connectionState) {
	c.state.Store(s)
}

func (c *Client) authenticate() error {
	// Read auth_required message from server
	var authRequired AuthChallenge

	err := c.read(&authRequired)
	if err != nil {
		return err
	}

	logger.Debug("Authenticating", "")

	// Send auth message with access token
	err = c.send(AuthRequest{
		Type:        "auth",
		AccessToken: c.cfg.Token,
	})
	if err != nil {
		return err
	}

	// Read auth_ok or auth_invalid response
	var authResponse AuthResponse

	err = c.read(&authResponse)
	if err != nil {
		return err
	}

	logger.Debug("Received auth response", "", "msg", authResponse)

	if authResponse.Type == "auth_invalid" {
		return fmt.Errorf("%w: %s", ErrAuthInvalid, authResponse.Message)
	}

	if authResponse.Type != "auth_ok" {
		return fmt.Errorf("%w: %s", ErrUnexpectedResponse, authResponse.Message)
	}

	logger.Debug("Authenticated", "")

	return nil
}

func (c *Client) shutdown() error {
	c.setState(stateDisconnected)

	if c.conn == nil {
		return nil
	}

	return c.conn.Close()
}

// heartbeat periodically sends a ping to Home Assistant to keep the connection
// active and generate traffic during quiet periods. The pong response resets
// the read deadline in listen(). If a ping fails to send, the connection is
// closed so listen() returns and reconnection is triggered.
func (c *Client) heartbeat(conn *websocket.Conn, done chan struct{}) {
	ticker := time.NewTicker(c.cfg.PingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			err := c.ping(conn)
			if err != nil {
				logger.Error("Heartbeat ping failed, closing connection", "", "error", err)

				// Force the connection closed so the listen loop returns and
				// the reconnection logic kicks in.
				_ = conn.Close()

				return
			}
		}
	}
}

// ping sends a Home Assistant ping message on the given connection.
func (c *Client) ping(conn *websocket.Conn) error {
	msg := CommandMessage{
		ID:   c.nextMsgID(),
		Type: MessageTypePing,
	}

	msgBytes, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	logger.DebugJSON("Writing message", "", string(msgBytes))

	return c.writeMessage(conn, websocket.TextMessage, msgBytes)
}

// Listen for messages from the websocket and dispatch to listener channels.
func (c *Client) listen(conn *websocket.Conn, done chan struct{}) {
	logger.Info("Connection established", "")

	defer func() {
		// Signal the heartbeat goroutine for this connection to stop.
		close(done)

		// Close the underlying socket so a stale/half-open connection is not
		// leaked server-side while we reconnect. Idempotent if already closed
		// (e.g. by shutdown() or the heartbeat).
		_ = conn.Close()

		// Close all pending response channels to unblock waiting callers
		c.mutex.Lock()
		for msgID, ch := range c.responses {
			// Safely close channel (recover from panic if already closed)
			func() {
				defer func() {
					_ = recover() // Ignore panic if channel already closed
				}()

				close(ch)
			}()
			delete(c.responses, msgID)
		}
		c.mutex.Unlock()

		// Set state to disconnected
		c.setState(stateDisconnected)

		// Signal disconnection to the Connection layer for reconnection
		if c.onDisconnected != nil {
			c.onDisconnected()
		}
	}()

	for {
		// Reset the read deadline before each read. If no data (including
		// heartbeat pong responses) arrives within ReadTimeout, ReadMessage
		// returns an error, the loop exits and reconnection is triggered. This
		// detects "stuck" connections that remain open but stop delivering data.
		err := conn.SetReadDeadline(time.Now().Add(c.cfg.ReadTimeout))
		if err != nil {
			logger.Error("Error setting read deadline", "", "error", err)

			return
		}

		_, msgBytes, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				logger.Info("Received close message", "")

				err := c.shutdown()
				if err != nil {
					logger.Error("Error during shutdown", "", "error", err)
				}

				return
			}

			// Log error and return gracefully instead of panicking
			logger.Error("Error reading from websocket", "", "error", err)

			return
		}

		logger.DebugJSON("Received message", "", string(msgBytes))

		// Get message ID
		var msg CommandMessage

		err = json.Unmarshal(msgBytes, &msg)
		if err != nil {
			logger.Error("Error unmarshalling message", "", "error", err)

			continue
		}

		// Pong responses to our heartbeat pings have no registered listener;
		// receiving one has already reset the read deadline above, so just
		// move on without logging a spurious "no listeners" warning.
		if msg.Type == MessageTypePong {
			continue
		}

		c.mutex.RLock()
		responseListenerCh, ok := c.responses[msg.ID]
		c.mutex.RUnlock()

		if !ok {
			logger.Warn("No listeners for message", "", "id", msg.ID)

			continue
		}

		// Deliver sequentially from this single read loop so messages reach the
		// listener in the order Home Assistant sent them. The channel is heavily
		// buffered (eventChannelBufferSize) so this send effectively never blocks;
		// the recover() tolerates a send to a channel closed during
		// shutdown/reconnect.
		func(responseListenerCh chan []byte) {
			defer func() {
				if r := recover(); r != nil {
					c.removeMessageResponseListener(msg.ID)
					logger.Debug("Removed listener due to panic sending to channel", "", "id", msg.ID)
				}
			}()

			responseListenerCh <- msgBytes
		}(responseListenerCh)
	}
}

// Generate a unique ID for each message.
func (c *Client) nextMsgID() int {
	return int(c.msgID.Add(1))
}

// Read a message from the websocket and unmarshal it into the target.
func (c *Client) read(target any) error {
	if c.conn == nil {
		return ErrNotConnected
	}

	_, msgBytes, err := c.conn.ReadMessage()
	if err != nil {
		return err
	}

	logger.DebugJSON("Received message", "", string(msgBytes))

	return json.Unmarshal(msgBytes, target)
}

// writeMessage serializes writes to the given connection (gorilla forbids
// concurrent writers) and bounds each write with a deadline. Without the
// deadline, a half-open or blackholed connection could wedge a write
// indefinitely while holding writeMutex, blocking reconnection and shutdown.
func (c *Client) writeMessage(conn *websocket.Conn, messageType int, data []byte) error {
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()

	err := conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if err != nil {
		return err
	}

	return conn.WriteMessage(messageType, data)
}

// Send a message to the websocket.
func (c *Client) send(msg any) error {
	msgBytes, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	if c.conn == nil {
		return ErrNotConnected
	}

	logger.DebugJSON("Writing message", "", string(msgBytes))

	return c.writeMessage(c.conn, websocket.TextMessage, msgBytes)
}

// Add a listener channel for a response to a specific sent message.
func (c *Client) addMessageResponseListener(msgID int) (ch chan []byte) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	ch = make(chan []byte, eventChannelBufferSize)
	c.responses[msgID] = ch

	return ch
}

func (c *Client) removeMessageResponseListener(msgID int) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	delete(c.responses, msgID)
}

// Send a message to the websocket and return a channel to listen for responses.
func (c *Client) sendMessageStreamResponses(msgBytes []byte) (ch chan []byte, err error) {
	var msg jsonMessage

	err = json.Unmarshal(msgBytes, &msg)
	if err != nil {
		return nil, err
	}

	msgID := c.nextMsgID()
	msg["id"] = msgID

	ch = c.addMessageResponseListener(msgID)

	err = c.send(msg)
	if err != nil {
		// Send failed, so no response will ever arrive; drop the listener we
		// just registered instead of leaking it in the responses map.
		c.removeMessageResponseListener(msgID)

		return nil, err
	}

	return ch, nil
}

// Send a message to the websocket and wait for a response.
func (c *Client) sendMessageWaitResponse(msgBytes []byte) (response []byte, err error) {
	responseChan, err := c.sendMessageStreamResponses(msgBytes)
	if err != nil {
		return nil, err
	}

	// Close channel after receiving first response
	defer func() {
		close(responseChan)
	}()

	return c.readMessageFromChannel(responseChan)
}

// Read a message from a listener channel.
func (c *Client) readMessageFromChannel(ch chan []byte) (response []byte, err error) {
	select {
	case res := <-ch:
		return res, nil
	case <-time.After(readTimeoutSeconds * time.Second):
		return nil, ErrReadTimeout
	}
}
