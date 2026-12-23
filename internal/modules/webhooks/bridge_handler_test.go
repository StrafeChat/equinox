package webhooks

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// bridgeApp mounts the bridge routes as routes/webhooks.go does, behind a fake RequireAuth
// that signs in X-Test-User.
func (w *bworld) bridgeApp() *fiber.App {
	h := NewHandler(w.svc, w.bm)
	app := fiber.New()
	requireAuth := func(c fiber.Ctx) error {
		uid, err := id.Parse(c.Get("X-Test-User"))
		if err != nil || w.users[uid] == nil {
			return c.SendStatus(http.StatusUnauthorized)
		}
		c.Locals(auth.LocalsKeyUser, w.users[uid])
		return c.Next()
	}
	app.Post("/rooms/:id/bridges", requireAuth, h.CreateBridge)
	app.Get("/rooms/:id/bridges", requireAuth, h.ListRoomBridges)
	b := app.Group("/bridges", requireAuth)
	b.Put("/:id/messages/external/:ext/reactions/:emoji/:external_user_id", h.React)
	b.Delete("/:id/messages/external/:ext/reactions/:emoji/:external_user_id", h.Unreact)
	b.Get("/:id/messages/external/:ext", h.ExternalLookup)
	b.Patch("/:id/messages/external/:ext", h.EditBridged)
	b.Delete("/:id/messages/external/:ext", h.DeleteBridged)
	b.Put("/:id/messages/:message_id/reactions/:emoji/:external_user_id", h.React)
	b.Get("/:id/messages/:message_id/external", h.MessageLookup)
	b.Put("/:id/messages/:message_id/external", h.LinkCopy)
	b.Patch("/:id/messages/:message_id", h.EditBridged)
	b.Delete("/:id/messages/:message_id", h.DeleteBridged)
	b.Get("/:id/messages", h.Backlog)
	b.Post("/:id/messages", h.Send)
	b.Get("/:id/puppets/:external_user_id", h.GetPuppet)
	b.Patch("/:id/puppets/:external_user_id", h.PatchPuppet)
	b.Delete("/:id/puppets/:external_user_id", h.ForgetPuppet)
	b.Get("/:id/blocks", h.ListBlocks)
	b.Put("/:id/blocks/:puppet_id", h.BlockPuppet)
	b.Delete("/:id/blocks/:puppet_id", h.UnblockPuppet)
	b.Get("/:id", h.GetBridge)
	b.Patch("/:id", h.PatchBridge)
	b.Delete("/:id", h.DeleteBridge)
	app.Get("/users/@me/bridge-consent", requireAuth, h.GetAccountConsent)
	app.Put("/users/@me/bridge-consent", requireAuth, h.PutAccountConsent)
	app.Get("/spaces/:id/members/@me/bridge-consent", requireAuth, h.GetMySpaceConsent)
	app.Put("/spaces/:id/members/@me/bridge-consent", requireAuth, h.PutMySpaceConsent)
	app.Get("/spaces/:id/bridge-consent", requireAuth, h.GetSpaceMode)
	app.Put("/spaces/:id/bridge-consent", requireAuth, h.PutSpaceMode)
	return app
}

// call makes one request as uid and decodes the answer (an object or an array).
func call(t *testing.T, app *fiber.App, uid int64, method, path, body string) (int, any) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", id.Format(uid))
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out any
	_ = json.Unmarshal(raw, &out)
	return res.StatusCode, out
}

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func TestBridgeHTTPContract(t *testing.T) {
	w := newBridgeWorld(t)
	app := w.bridgeApp()
	room := id.Format(roomA)

	// Create, as the bot that will drive it.
	st, out := call(t, app, viewer, "POST", "/rooms/"+room+"/bridges", `{"platform":"discord","name":"Discord"}`)
	if st != http.StatusBadRequest || obj(out)["code"] != "driver_unsupported" {
		t.Errorf("person create: %d %v", st, out)
	}
	w.bsp.closed[roomA] = 5
	st, out = call(t, app, driverBot, "POST", "/rooms/"+room+"/bridges", `{"platform":"discord","name":"Discord"}`)
	if st != http.StatusConflict || obj(out)["code"] != "private_room_ack_required" || obj(out)["audience"] != float64(5) {
		t.Errorf("private: %d %v", st, out)
	}
	delete(w.bsp.closed, roomA)
	st, out = call(t, app, driverBot, "POST", "/rooms/"+room+"/bridges",
		`{"platform":"discord","name":"Discord #general","remote":{"name":"Example #general","url":"https://discord.com/channels/1/2"},"settings":{"relay_bots":true}}`)
	b := obj(out)
	if st != http.StatusCreated || b["type"] != float64(TypeBridge) || b["driver"] != "bot" || b["driver_id"] != id.Format(driverBot) ||
		b["state"] != "active" || obj(b["settings"])["relay_bots"] != true || obj(b["settings"])["reply_pings"] != true || b["token"] != nil {
		t.Fatalf("create: %d %v", st, out)
	}
	bid := b["id"].(string)

	// Anyone who can view the room sees the summary.
	st, out = call(t, app, viewer, "GET", "/rooms/"+room+"/bridges", "")
	list, _ := out.([]any)
	if st != 200 || len(list) != 1 || obj(list[0])["platform"] != "discord" || obj(list[0])["settings"] != nil || obj(list[0])["driver_name"] != "Strife" {
		t.Errorf("list: %d %v", st, out)
	}
	if st, _ := call(t, app, viewer, "GET", "/bridges/"+bid, ""); st != http.StatusForbidden {
		t.Errorf("viewer get: %d", st)
	}

	// Send as a puppet; a retry is a duplicate.
	send := `{"external_user":{"id":"81726354","name":"Alice","avatar_url":"https://cdn.discordapp.com/a.png","bot":false},"external_message_id":"1300","content":"hello from discord"}`
	st, out = call(t, app, driverBot, "POST", "/bridges/"+bid+"/messages", send)
	m := obj(out)
	if st != 200 || m["puppet_id"] == nil || m["duplicate"] != nil || m["plaintext"] != "hello from discord" {
		t.Fatalf("send: %d %v", st, out)
	}
	puppet := m["puppet_id"].(string)
	msgID := m["id"].(string)
	st, out = call(t, app, driverBot, "POST", "/bridges/"+bid+"/messages", send)
	if st != 200 || obj(out)["duplicate"] != true || obj(out)["id"] != msgID {
		t.Errorf("resend: %d %v", st, out)
	}
	st, out = call(t, app, driverBot, "POST", "/bridges/"+bid+"/messages?wait=false",
		`{"external_user":{"id":"81726354"},"external_message_id":"1301","content":"x","reply_to":{"external_message_id":"missing"}}`)
	if st != http.StatusNoContent {
		t.Errorf("wait=false: %d %v", st, out)
	}
	st, out = call(t, app, driverBot, "POST", "/bridges/"+bid+"/messages",
		`{"external_user":{"id":"81726354"},"external_message_id":"1302","content":"x","reply_to":{"external_message_id":"missing"}}`)
	if st != 200 || obj(out)["reply_dropped"] != true {
		t.Errorf("reply dropped: %d %v", st, out)
	}
	if st, out := call(t, app, otherDriver, "POST", "/bridges/"+bid+"/messages", send); st != http.StatusForbidden || obj(out)["code"] != "not_driver" {
		t.Errorf("not the driver: %d %v", st, out)
	}

	// By external id: edit, lookup, react (emoji percent-encoded), delete.
	st, out = call(t, app, driverBot, "PATCH", "/bridges/"+bid+"/messages/external/1300", `{"content":"edited"}`)
	if st != 200 || obj(out)["plaintext"] != "edited" {
		t.Errorf("edit: %d %v", st, out)
	}
	st, out = call(t, app, driverBot, "GET", "/bridges/"+bid+"/messages/external/1300", "")
	if st != 200 || obj(out)["message_id"] != msgID || obj(out)["direction"] != "inbound" || len(obj(out)["parts"].([]any)) != 1 {
		t.Errorf("lookup: %d %v", st, out)
	}
	if st, out := call(t, app, driverBot, "PUT", "/bridges/"+bid+"/messages/external/1300/reactions/"+url.PathEscape("👍")+"/81726354", ""); st != http.StatusNoContent {
		t.Errorf("react: %d %v", st, out)
	}
	if r := w.bm.reacts[len(w.bm.reacts)-1]; r.emoji != "👍" || id.Format(r.puppet.PuppetID) != puppet {
		t.Errorf("reaction %+v", r)
	}
	if st, out := call(t, app, driverBot, "PUT", "/bridges/"+bid+"/messages/external/1300/reactions/"+url.PathEscape("👍")+"/nobody", ""); st != http.StatusNotFound || obj(out)["code"] != "unknown_puppet" {
		t.Errorf("unknown puppet: %d %v", st, out)
	}
	// The driver's view of the puppet carries the external id; nobody else's does.
	st, out = call(t, app, driverBot, "GET", "/bridges/"+bid+"/puppets/81726354", "")
	if st != 200 || obj(out)["external_user_id"] != "81726354" || obj(out)["name"] != "Alice" || obj(out)["blocked"] != false {
		t.Errorf("puppet: %d %v", st, out)
	}

	// Copies out and the reverse lookup.
	person := w.say(viewer, roomA, "a person")
	if st, out := call(t, app, driverBot, "PUT", "/bridges/"+bid+"/messages/"+id.Format(person.ID)+"/external", `{"external_message_id":"d-9"}`); st != http.StatusNoContent {
		t.Errorf("link: %d %v", st, out)
	}
	st, out = call(t, app, driverBot, "GET", "/bridges/"+bid+"/messages/"+id.Format(person.ID)+"/external", "")
	if l, _ := out.([]any); st != 200 || len(l) != 1 || obj(l[0])["external_message_id"] != "d-9" || obj(l[0])["direction"] != "outbound" {
		t.Errorf("reverse: %d %v", st, out)
	}
	if st, out := call(t, app, driverBot, "PUT", "/bridges/"+bid+"/messages/"+msgID+"/external", `{"external_message_id":"d-9"}`); st != http.StatusConflict || obj(out)["code"] != "external_message_conflict" {
		t.Errorf("conflict: %d %v", st, out)
	}

	// Backlog.
	st, out = call(t, app, driverBot, "GET", "/bridges/"+bid+"/messages?limit=10", "")
	if l, _ := out.([]any); st != 200 || len(l) != 1 || obj(l[0])["bridge_id"] != bid {
		t.Errorf("backlog: %d %v", st, out)
	}

	// Moderation.
	if st, _ := call(t, app, viewer, "PUT", "/bridges/"+bid+"/blocks/"+puppet, `{"reason":"x"}`); st != http.StatusForbidden {
		t.Errorf("viewer block: %d", st)
	}
	if st, out := call(t, app, modMessages, "PUT", "/bridges/"+bid+"/blocks/"+puppet, `{"reason":"spam"}`); st != http.StatusNoContent {
		t.Errorf("block: %d %v", st, out)
	}
	st, out = call(t, app, modMessages, "GET", "/bridges/"+bid+"/blocks", "")
	if l, _ := out.([]any); st != 200 || len(l) != 1 || obj(l[0])["puppet_id"] != puppet || obj(l[0])["reason"] != "spam" || obj(obj(l[0])["blocked_by"])["id"] != id.Format(modMessages) {
		t.Errorf("blocks: %d %v", st, out)
	}
	if st, out := call(t, app, driverBot, "POST", "/bridges/"+bid+"/messages", strings.Replace(send, "1300", "1400", 1)); st != http.StatusForbidden || obj(out)["code"] != "puppet_blocked" {
		t.Errorf("blocked: %d %v", st, out)
	}
	if st, _ := call(t, app, modMessages, "DELETE", "/bridges/"+bid+"/blocks/"+puppet, ""); st != http.StatusNoContent {
		t.Errorf("unblock: %d", st)
	}

	// Pausing and the bridge_inactive refusal.
	if st, out := call(t, app, manager, "PATCH", "/bridges/"+bid, `{"state":"paused"}`); st != 200 || obj(out)["state_reason"] != "paused_by_manager" {
		t.Errorf("pause: %d %v", st, out)
	}
	st, out = call(t, app, driverBot, "POST", "/bridges/"+bid+"/messages", strings.Replace(send, "1300", "1500", 1))
	if st != http.StatusForbidden || obj(out)["code"] != "bridge_inactive" || obj(out)["state"] != "paused" || obj(out)["state_reason"] != "paused_by_manager" {
		t.Errorf("inactive: %d %v", st, out)
	}
	if st, out := call(t, app, manager, "PATCH", "/bridges/"+bid, `{"room_id":"101"}`); st != http.StatusBadRequest || obj(out)["code"] != "unsupported_field" {
		t.Errorf("move: %d %v", st, out)
	}

	// Consent.
	if st, out := call(t, app, viewer, "GET", "/users/@me/bridge-consent", ""); st != 200 || obj(out)["default"] != nil {
		t.Errorf("account: %d %v", st, out)
	}
	if st, out := call(t, app, viewer, "PUT", "/users/@me/bridge-consent", `{"default":"deny"}`); st != 200 || obj(out)["default"] != "deny" {
		t.Errorf("account put: %d %v", st, out)
	}
	if st, out := call(t, app, viewer, "PUT", "/users/@me/bridge-consent", `{"default":"sometimes"}`); st != http.StatusBadRequest || obj(out)["code"] != "invalid_consent" {
		t.Errorf("bad default: %d %v", st, out)
	}
	sp := id.Format(fxSpace)
	st, out = call(t, app, viewer, "GET", "/spaces/"+sp+"/members/@me/bridge-consent", "")
	if st != 200 || obj(out)["state"] != "inherit" || obj(out)["mode"] != "optout" || obj(out)["effective"] != "deny" {
		t.Errorf("space consent: %d %v", st, out)
	}
	st, out = call(t, app, viewer, "PUT", "/spaces/"+sp+"/members/@me/bridge-consent", `{"state":"allow"}`)
	if st != 200 || obj(out)["state"] != "allow" || obj(out)["effective"] != "allow" {
		t.Errorf("space consent put: %d %v", st, out)
	}
	if st, _ := call(t, app, stranger, "GET", "/spaces/"+sp+"/members/@me/bridge-consent", ""); st != http.StatusNotFound {
		t.Errorf("stranger: %d", st)
	}
	if st, out := call(t, app, viewer, "PUT", "/spaces/"+sp+"/bridge-consent", `{"mode":"optin"}`); st != http.StatusForbidden || obj(out)["permission"] != "MANAGE_SPACE" {
		t.Errorf("mode without Manage Space: %d %v", st, out)
	}
	if st, out := call(t, app, owner, "PUT", "/spaces/"+sp+"/bridge-consent", `{"mode":"optin"}`); st != 200 || obj(out)["mode"] != "optin" {
		t.Errorf("mode: %d %v", st, out)
	}
	if st, out := call(t, app, viewer, "GET", "/spaces/"+sp+"/bridge-consent", ""); st != 200 || obj(out)["mode"] != "optin" {
		t.Errorf("mode read: %d %v", st, out)
	}

	// Unbridging.
	if st, _ := call(t, app, viewer, "DELETE", "/bridges/"+bid, ""); st != http.StatusForbidden {
		t.Errorf("viewer delete: %d", st)
	}
	if st, _ := call(t, app, driverBot, "DELETE", "/bridges/"+bid, `{"reason":"moving"}`); st != http.StatusNoContent {
		t.Errorf("delete: %d", st)
	}
	if st, out := call(t, app, driverBot, "GET", "/bridges/"+bid, ""); st != http.StatusNotFound || obj(out)["code"] != "unknown_bridge" {
		t.Errorf("gone: %d %v", st, out)
	}
}

func TestBacklogCursorPastFilteredMessages(t *testing.T) {
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	app := w.bridgeApp()
	if _, err := w.svc.SetMySpaceConsent(t.Context(), w.user(viewer), fxSpace, ConsentDeny); err != nil {
		t.Fatal(err)
	}
	w.say(viewer, roomA, "hidden one")
	last := w.say(viewer, roomA, "hidden two")
	w.say(modMessages, roomA, "visible")
	path := "/bridges/" + id.Format(b.ID) + "/messages?limit=2&with_cursor=true"
	status, out := call(t, app, driverBot, "GET", path, "")
	list, ok := obj(out)["messages"].([]any)
	if status != 200 || !ok || len(list) != 0 || obj(out)["next_after"] != id.Format(last.ID) {
		t.Fatalf("filtered page: %d %v", status, out)
	}
	status, out = call(t, app, driverBot, "GET", path+"&after="+obj(out)["next_after"].(string), "")
	list, ok = obj(out)["messages"].([]any)
	if status != 200 || !ok || len(list) != 1 || obj(obj(list[0])["message"])["plaintext"] != "visible" || obj(out)["next_after"] != nil {
		t.Fatalf("final page: %d %v", status, out)
	}
}

func TestPuppetBotPatch(t *testing.T) {
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	app := w.bridgeApp()
	path := "/bridges/" + id.Format(b.ID)
	status, out := call(t, app, driverBot, "POST", path+"/messages", `{"external_user":{"id":"81","name":"Helper","bot":true},"external_message_id":"abc","content":"hello"}`)
	if status != 200 {
		t.Fatalf("send: %d %v", status, out)
	}
	for _, tc := range []struct {
		patch string
		want  bool
	}{{`{"name":"Helper Two"}`, true}, {`{"bot":false}`, false}, {`{"bot":true}`, true}} {
		status, out = call(t, app, driverBot, "PATCH", path+"/puppets/81", tc.patch)
		if status != 200 || obj(out)["bot"] != tc.want {
			t.Errorf("patch %s: %d %v", tc.patch, status, out)
		}
	}
}
