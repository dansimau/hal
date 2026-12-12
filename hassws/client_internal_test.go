package hassws

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"gotest.tools/v3/assert"
)

func TestNewClientReadTimeoutDefaults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		pingInterval     time.Duration
		readTimeout      time.Duration
		wantPingInterval time.Duration
		wantReadTimeout  time.Duration
	}{
		{
			name:             "defaults applied when unset",
			wantPingInterval: defaultPingInterval,
			wantReadTimeout:  2 * defaultPingInterval,
		},
		{
			name:             "read timeout derived from custom ping interval",
			pingInterval:     90 * time.Second,
			wantPingInterval: 90 * time.Second,
			wantReadTimeout:  180 * time.Second,
		},
		{
			name:             "explicit read timeout above ping interval is kept",
			pingInterval:     30 * time.Second,
			readTimeout:      45 * time.Second,
			wantPingInterval: 30 * time.Second,
			wantReadTimeout:  45 * time.Second,
		},
		{
			name:             "read timeout not larger than ping interval is bumped",
			pingInterval:     30 * time.Second,
			readTimeout:      20 * time.Second,
			wantPingInterval: 30 * time.Second,
			wantReadTimeout:  60 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := NewClient(ClientConfig{
				PingInterval: tc.pingInterval,
				ReadTimeout:  tc.readTimeout,
			})

			assert.Equal(t, tc.wantPingInterval, c.cfg.PingInterval)
			assert.Equal(t, tc.wantReadTimeout, c.cfg.ReadTimeout)
		})
	}
}

func TestWebsocketURL(t *testing.T) {
	t.Parallel()

	const plainURL = "ws://homeassistant:8123/api/websocket"

	tests := []struct {
		host    string
		want    string
		wantErr bool
	}{
		{host: "homeassistant:8123", want: plainURL},
		{host: "http://homeassistant:8123", want: plainURL},
		{host: "ws://homeassistant:8123", want: plainURL},
		{host: "https://homeassistant", want: "wss://homeassistant/api/websocket"},
		{host: "https://homeassistant:443/", want: "wss://homeassistant:443/api/websocket"},
		{host: "wss://homeassistant", want: "wss://homeassistant/api/websocket"},
		{host: "https://example.com/ha", want: "wss://example.com/ha/api/websocket"},
		{host: "ftp://homeassistant", wantErr: true},
		{host: "https://", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			t.Parallel()

			got, err := websocketURL(tt.host)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidHost) {
					t.Fatalf("expected ErrInvalidHost, got %q, %v", got, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDialerInsecureSkipVerify(t *testing.T) {
	t.Parallel()

	upgrader := websocket.Upgrader{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}

		_ = conn.Close()
	}))
	t.Cleanup(server.Close)

	wsURL, err := websocketURL(server.URL)
	assert.NilError(t, err)

	// The test server's certificate is self-signed, so a verifying dialer
	// must reject it.
	_, resp, err := newDialer(false).Dial(wsURL, nil)
	if resp != nil {
		_ = resp.Body.Close()
	}

	assert.ErrorContains(t, err, "certificate")

	conn, resp, err := newDialer(true).Dial(wsURL, nil)
	if resp != nil {
		_ = resp.Body.Close()
	}

	assert.NilError(t, err)
	assert.NilError(t, conn.Close())

	// Skipping verification must not mutate the shared default dialer.
	assert.Assert(t, websocket.DefaultDialer.TLSClientConfig == nil)
}
