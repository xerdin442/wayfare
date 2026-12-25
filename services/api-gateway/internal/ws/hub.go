package ws

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xerdin442/wayfare/shared/metrics"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	writeWait      = 10 * time.Second
	pongWait       = 30 * time.Second
	pingPeriod     = 20 * time.Second
	maxMessageSize = 8 << 10
	sendBufferSize = 64
)

const (
	CloseReplaced     = 4000
	CloseTokenExpired = 4001
)

type Client struct {
	ID     string
	UserID string
	Role   types.UserRole

	conn      *websocket.Conn
	send      chan []byte
	done      chan struct{}
	closeOnce sync.Once
}

func NewClient(conn *websocket.Conn, userID string, role types.UserRole) *Client {
	conn.SetReadLimit(maxMessageSize)
	conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	return &Client{
		ID:     rand.Text(),
		UserID: userID,
		Role:   role,
		conn:   conn,
		send:   make(chan []byte, sendBufferSize),
		done:   make(chan struct{}),
	}
}

func (c *Client) Send(msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return c.SendRaw(data)
}

// SendRaw queues an already-encoded message. The slice is not copied, so callers
// must not reuse it after the call.
func (c *Client) SendRaw(data []byte) error {
	select {
	case <-c.done:
		return util.ErrClientClosed
	default:
	}

	select {
	case c.send <- data:
		return nil
	case <-c.done:
		return util.ErrClientClosed
	default:
		c.Close(websocket.ClosePolicyViolation, "too many unsent messages")
		return util.ErrSlowClient
	}
}

func (c *Client) Read() ([]byte, error) {
	_, msg, err := c.conn.ReadMessage()
	return msg, err
}

func (c *Client) WritePump() {
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()

	for {
		select {
		case <-c.done:
			return
		case msg := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				c.Close(websocket.CloseAbnormalClosure, "")
				return
			}
		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				c.Close(websocket.CloseAbnormalClosure, "")
				return
			}
		}
	}
}

func (c *Client) Close(code int, reason string) {
	c.closeOnce.Do(func() {
		close(c.done)
		if code != websocket.CloseAbnormalClosure {
			c.conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(code, reason),
				time.Now().Add(writeWait),
			)
		}
		c.conn.Close()
	})
}

type Hub struct {
	mu      sync.RWMutex
	clients map[string]*Client
}

func NewHub() *Hub {
	return &Hub{clients: make(map[string]*Client)}
}

func (h *Hub) Register(c *Client) *Client {
	h.mu.Lock()
	defer h.mu.Unlock()

	previous := h.clients[c.UserID]
	h.clients[c.UserID] = c
	return previous
}

func (h *Hub) Unregister(c *Client) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.clients[c.UserID] != c {
		return false
	}
	delete(h.clients, c.UserID)
	return true
}

func (h *Hub) Get(userID string) (*Client, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	c, ok := h.clients[userID]
	return c, ok
}

// RegisterMetrics reports the number of open connections for each role.
func (h *Hub) RegisterMetrics() {
	metrics.NewGauge("websocket.connections", "Open WebSocket connections on this replica",
		func(_ context.Context, o metric.Int64Observer) error {
			for role, count := range h.countByRole() {
				o.Observe(count, metric.WithAttributes(attribute.String("role", string(role))))
			}
			return nil
		},
	)
}

// countByRole includes roles without connections, so their series drop to zero.
func (h *Hub) countByRole() map[types.UserRole]int64 {
	h.mu.RLock()
	defer h.mu.RUnlock()

	counts := map[types.UserRole]int64{types.RoleDriver: 0, types.RoleRider: 0}
	for _, c := range h.clients {
		counts[c.Role]++
	}
	return counts
}
