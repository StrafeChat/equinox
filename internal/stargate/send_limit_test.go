package stargate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestSendPayloadLimit(t *testing.T) {
	rdb, pubs := rawRedis(t)
	h := NewHubWithConfig(HubConfig{Redis: rdb, Authorizer: &periodicRoomAuthorizer{}})
	h.subscriptionConfirmed()
	server := httptest.NewServer(NewServer(ServerConfig{Hub: h, Resolver: &revalidationResolver{}}))
	defer server.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/events", http.Header{"Authorization": []string{"Bearer aa"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	read := func(want int) {
		t.Helper()
		var frame struct {
			Op int          `json:"op"`
			D  ErrorPayload `json:"d"`
		}
		if err := c.ReadJSON(&frame); err != nil || frame.Op != want || want == OpError && frame.D.Code != 4003 {
			t.Fatalf("want op %d, got %+v, %v", want, frame, err)
		}
	}
	write := func(op int, d any) {
		t.Helper()
		if err := c.WriteJSON(ClientMessage{Op: op, D: d}); err != nil {
			t.Fatal(err)
		}
	}
	read(OpReady)
	write(OpSubscribe, SubscribePayload{SpaceID: "300"})
	payload := SendPayload{SpaceID: "300", Type: "ping", Content: ""}
	empty, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	exact := strings.Repeat("x", 4096-len(empty))
	payload.Content = exact + "x"
	write(OpSend, payload)
	payload.Content = exact
	write(OpSend, payload)
	write(OpPing, nil)
	read(OpError)
	read(OpPong)
	msgs := pubs.take()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Payload, `"content":"`+exact+`"`) {
		t.Fatalf("want only the 4096-byte event, got %d publications", len(msgs))
	}
}
