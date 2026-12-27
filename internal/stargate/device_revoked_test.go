package stargate

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Removing a device closes the connections of its own session once they have been told, and
// nobody else's. Without a session in the event (a browser retiring its own old device) all stay.
func TestARemovedDevicesSessionIsCutOff(t *testing.T) {
	h, _, rdb, pubs := grantHub(t, newFake(nil))
	phone, phoneTab, laptop, stranger := addSocket(h, 8), addSocket(h, 8), addSocket(h, 8), addSocket(h, 9)
	phone.sessionID, phoneTab.sessionID, laptop.sessionID, stranger.sessionID = 100, 100, 101, 100
	all := []*Client{phone, phoneTab, laptop, stranger}
	for _, c := range all {
		c.conn = &recoveryConn{}
	}
	h.regMu.Lock()
	h.byUser = map[int64]map[*Client]struct{}{8: {phone: {}, phoneTab: {}, laptop: {}}, 9: {stranger: {}}}
	h.regMu.Unlock()

	revoke := func(data map[string]interface{}) {
		t.Helper()
		PublishToUser(context.Background(), rdb, 8, DeviceRevokedEvent, data, "")
		for _, m := range pubs.take() {
			h.handleRedisMessage(m)
		}
		time.Sleep(700 * time.Millisecond)
	}
	revoke(map[string]interface{}{"user_id": "8", "device_id": "10"})
	for i, c := range all {
		if c.hungUp.Load() {
			t.Fatalf("socket %d was closed though no session ended", i)
		}
	}
	drain(phone)
	revoke(map[string]interface{}{"user_id": "8", "device_id": "10", "session_id": "100"})
	if !phone.hungUp.Load() || !phoneTab.hungUp.Load() {
		t.Error("the removed device is still connected")
	}
	if laptop.hungUp.Load() || stranger.hungUp.Load() {
		t.Error("someone else was cut off")
	}
	select {
	case raw := <-phone.send:
		if !strings.Contains(string(raw), DeviceRevokedEvent) {
			t.Errorf("heard %s", raw)
		}
	default:
		t.Error("the device was not told before it was cut off")
	}
}
