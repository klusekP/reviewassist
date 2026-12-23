package services

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

const (
	MessageTypeReview     = "review"
	MessageTypeReviewPart = "review_part"
	MessageTypeError      = "review_error"
	MessageTypeDevTask    = "dev_task"
	MessageTypeStarted    = "review_started"
	MessageTypeMRChanged  = "mr_changed"
)

type WSMessage struct {
	Type       string      `json:"type"`
	ProjectID  int         `json:"project_id,omitempty"`
	MrID       int         `json:"mr_id,omitempty"`
	Review     interface{} `json:"review,omitempty"`
	File       string      `json:"file,omitempty"`
	FileIndex  int         `json:"file_index,omitempty"`
	TotalFiles int         `json:"total_files,omitempty"`
	Error      string      `json:"error,omitempty"`
	Message    string      `json:"message,omitempty"`
	TaskID     int64       `json:"task_id,omitempty"`
	Status     string      `json:"status,omitempty"`

	Progress *ReviewProgress `json:"progress,omitempty"`
}

type WSHub struct {
	clients    map[*websocket.Conn]bool
	broadcast  chan []byte
	register   chan *websocket.Conn
	unregister chan *websocket.Conn
	mu         sync.RWMutex
}

func NewWSHub() *WSHub {
	return &WSHub{
		clients:    make(map[*websocket.Conn]bool),
		broadcast:  make(chan []byte, 256),
		register:   make(chan *websocket.Conn),
		unregister: make(chan *websocket.Conn),
	}
}

func (h *WSHub) Run() {
	for {
		select {
		case client := <-h.register:
			h.mu.Lock()
			h.clients[client] = true
			h.mu.Unlock()
			logrus.Infof("[WS] Client connected, total: %d", len(h.clients))

		case client := <-h.unregister:
			h.mu.Lock()
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				client.Close()
			}
			h.mu.Unlock()

		case message := <-h.broadcast:
			// drop broken clients here: sending to h.unregister from this goroutine would deadlock
			h.mu.Lock()
			for client := range h.clients {
				_ = client.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if err := client.WriteMessage(websocket.TextMessage, message); err != nil {
					logrus.Warnf("[WS] Write error: %v", err)
					delete(h.clients, client)
					client.Close()
				}
			}
			h.mu.Unlock()
		}
	}
}

func (h *WSHub) BroadcastReviewPart(projectID, mrID int, file string, fileIndex, totalFiles int, review interface{}) {
	msg := WSMessage{
		Type:       MessageTypeReviewPart,
		ProjectID:  projectID,
		MrID:       mrID,
		File:       file,
		FileIndex:  fileIndex,
		TotalFiles: totalFiles,
		Review:     review,
	}
	data, err := json.Marshal(msg)
	if err != nil {
		logrus.Errorf("[WS] Marshal error: %v", err)
		return
	}
	h.broadcast <- data
	logrus.Infof("[WS] Broadcast review part for MR %d file %s (%d/%d)", mrID, file, fileIndex+1, totalFiles)
}

func (h *WSHub) BroadcastReview(projectID, mrID int, review interface{}) {
	msg := WSMessage{Type: MessageTypeReview, ProjectID: projectID, MrID: mrID, Review: review}
	data, err := json.Marshal(msg)
	if err != nil {
		logrus.Errorf("[WS] Marshal error: %v", err)
		return
	}
	h.broadcast <- data
	logrus.Infof("[WS] Broadcast review for MR %d to %d clients", mrID, len(h.clients))
}

// BroadcastReviewStarted lets every open panel show a review it did not start itself.
func (h *WSHub) BroadcastReviewStarted(p ReviewProgress) {
	h.notify(WSMessage{Type: MessageTypeStarted, ProjectID: p.ProjectID, MrID: p.IID, Progress: &p})
}

// BroadcastMRChanged tells the panel that the app created a merge request or pushed to it.
func (h *WSHub) BroadcastMRChanged(projectID, mrID int) {
	h.notify(WSMessage{Type: MessageTypeMRChanged, ProjectID: projectID, MrID: mrID})
}

// BroadcastDevTask tells the panel that a development task changed; the panel then fetches the
// details over HTTP.
func (h *WSHub) BroadcastDevTask(taskID int64, status string) {
	h.notify(WSMessage{Type: MessageTypeDevTask, TaskID: taskID, Status: status})
}

// notify never blocks: a lost notification only delays the refresh of the panel.
func (h *WSHub) notify(msg WSMessage) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	select {
	case h.broadcast <- data:
	default:
	}
}

func (h *WSHub) HandleWS(c *gin.Context) {
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		logrus.Warnf("[WS] Upgrade error: %v", err)
		return
	}
	h.register <- conn
	defer func() { h.unregister <- conn }()

	// Read loop - keep connection alive, handle pings
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}
}

func (h *WSHub) BroadcastReviewError(projectID, mrID int, errMsg string) {
	msg := WSMessage{Type: MessageTypeError, ProjectID: projectID, MrID: mrID, Error: errMsg, Message: errMsg}
	data, err := json.Marshal(msg)
	if err != nil {
		logrus.Errorf("[WS] Marshal error: %v", err)
		return
	}
	h.broadcast <- data
}
