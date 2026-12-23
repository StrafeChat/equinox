package webhooks

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

type echoSerializer struct{}

func (echoSerializer) MessageJSON(_ context.Context, m *messages.Message, _ []messages.ReactionSummary) map[string]interface{} {
	out := map[string]interface{}{"id": id.Format(m.ID), "plaintext": m.Plaintext}
	if m.WebhookID != nil {
		out["webhook_id"] = id.Format(*m.WebhookID)
	}
	return out
}

// app mounts the routes as routes/webhooks.go does, with a fake RequireAuth that signs in
// the user named by X-Test-User.
func (w *world) app() *fiber.App {
	h := NewHandler(w.svc, echoSerializer{})
	app := fiber.New()
	requireAuth := func(c fiber.Ctx) error {
		uid, err := id.Parse(c.Get("X-Test-User"))
		if err != nil || w.users[uid] == nil {
			return c.SendStatus(http.StatusUnauthorized)
		}
		c.Locals(auth.LocalsKeyUser, w.users[uid])
		return c.Next()
	}
	app.Post("/rooms/:id/webhooks", requireAuth, h.Create)
	app.Get("/rooms/:id/webhooks", requireAuth, h.ListRoom)
	app.Post("/webhooks/:id/token", requireAuth, h.ResetToken)
	app.Get("/webhooks/:id/messages/:message_id", h.GetMessage)
	app.Patch("/webhooks/:id/messages/:message_id", h.EditMessage)
	app.Delete("/webhooks/:id/messages/:message_id", h.DeleteMessage)
	app.Get("/webhooks/:id", TokenOr(h.GetWithToken), requireAuth, h.Get)
	app.Patch("/webhooks/:id", TokenOr(h.PatchWithToken), requireAuth, h.Patch)
	app.Delete("/webhooks/:id", TokenOr(h.DeleteWithToken), requireAuth, h.Delete)
	app.Post("/webhooks/:id", h.Execute)
	app.Get("/webhooks/:id/:token", h.GetWithToken)
	app.Post("/webhooks/:id/:token", h.Execute)
	app.Post("/webhooks/:id/:token/github", h.GitHub)
	app.Delete("/webhooks/:id/:token", h.DeleteWithToken)
	app.Patch("/webhooks/:id/:token/messages/:message_id", h.EditMessage)
	return app
}

func do(t *testing.T, app *fiber.App, method, path string, body io.Reader, headers map[string]string) (int, map[string]any, http.Header) {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	if body != nil && headers["Content-Type"] == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return res.StatusCode, out, res.Header
}

func jsonBody(v any) io.Reader {
	b, _ := json.Marshal(v)
	return bytes.NewReader(b)
}

func TestHTTPCreateShowsTheTokenOnce(t *testing.T) {
	w := newWorld(t)
	app := w.app()
	status, body, _ := do(t, app, "POST", "/rooms/100/webhooks", jsonBody(map[string]any{"name": "CI", "avatar": "data:image/png;base64,iVBORw0KGgoAAAAA"}), map[string]string{"X-Test-User": "1"})
	if status != 201 {
		t.Fatalf("create %d %v", status, body)
	}
	token, _ := body["token"].(string)
	wid, _ := body["id"].(string)
	if !strings.HasPrefix(token, "swh_") || !strings.HasSuffix(body["url"].(string), "/webhooks/"+wid+"/"+token) || body["creator"] == nil {
		t.Fatalf("create body %v", body)
	}
	if !strings.HasPrefix(body["avatar"].(string), "https://cdn.test/v1/webhooks/"+wid+"/") {
		t.Errorf("avatar %v", body["avatar"])
	}
	// A manager's GET has no token; the token's GET (header form) has no creator either.
	status, body, _ = do(t, app, "GET", "/webhooks/"+wid, nil, map[string]string{"X-Test-User": "1"})
	if status != 200 || body["token"] != nil || body["creator"] == nil {
		t.Errorf("manager get %d %v", status, body)
	}
	status, body, _ = do(t, app, "GET", "/webhooks/"+wid, nil, map[string]string{"Authorization": "Webhook " + token})
	if status != 200 || body["token"] != nil || body["creator"] != nil || body["name"] != "CI" {
		t.Errorf("token get %d %v", status, body)
	}
	status, body, _ = do(t, app, "GET", "/webhooks/"+wid+"/swh_nope", nil, nil)
	if status != 401 || body["code"] != "invalid_webhook_token" {
		t.Errorf("bad token %d %v", status, body)
	}
	status, body, _ = do(t, app, "GET", "/webhooks/1/"+token, nil, nil)
	if status != 404 || body["code"] != "unknown_webhook" {
		t.Errorf("unknown webhook %d %v", status, body)
	}
	// Refusals carry their codes.
	status, body, _ = do(t, app, "POST", "/rooms/100/webhooks", jsonBody(map[string]any{"name": "Everyone"}), map[string]string{"X-Test-User": "1"})
	if status != 400 || body["code"] != "invalid_name" || body["reason"] != "reserved" {
		t.Errorf("reserved name %d %v", status, body)
	}
	status, body, _ = do(t, app, "POST", "/rooms/103/webhooks", jsonBody(map[string]any{"name": "CI"}), map[string]string{"X-Test-User": "1"})
	if status != 409 || body["code"] != "room_encrypted" {
		t.Errorf("encrypted %d %v", status, body)
	}
	status, body, _ = do(t, app, "POST", "/rooms/100/webhooks", jsonBody(map[string]any{"name": "CI"}), map[string]string{"X-Test-User": "3"})
	if status != 403 || body["code"] != "missing_permissions" || body["permission"] != "MANAGE_WEBHOOKS" {
		t.Errorf("viewer %d %v", status, body)
	}
}

func TestHTTPExecute(t *testing.T) {
	w := newWorld(t)
	app := w.app()
	c := w.create(t, owner, roomA, "CI")
	wid := id.Format(c.Webhook.ID)

	status, _, _ := do(t, app, "POST", "/webhooks/"+wid, jsonBody(map[string]any{"content": "hi"}), map[string]string{"Authorization": "Webhook " + c.Token})
	if status != 204 {
		t.Fatalf("header execute %d", status)
	}
	status, body, _ := do(t, app, "POST", "/webhooks/"+wid+"/"+c.Token+"?wait=true", jsonBody(map[string]any{
		"content": "hello", "username": "Deploys", "allowed_mentions": map[string]any{"parse": []string{}}, "tts": true, "components": []any{},
	}), nil)
	if status != 200 || body["webhook_id"] != wid || body["plaintext"] != "hello" {
		t.Fatalf("url execute %d %v", status, body)
	}
	if am := w.msgs.sent[1].AllowedMentions; am == nil || len(am.Parse) != 0 {
		t.Errorf("allowed_mentions %+v", am)
	}
	for field, payload := range map[string]map[string]any{
		"poll":         {"content": "x", "poll": map[string]any{"question": map[string]any{"text": "?"}}},
		"thread_name":  {"content": "x", "thread_name": "new post"},
		"applied_tags": {"content": "x", "applied_tags": []string{"1"}},
	} {
		status, body, _ = do(t, app, "POST", "/webhooks/"+wid+"/"+c.Token, jsonBody(payload), nil)
		if status != 400 || body["code"] != "unsupported_field" || body["field"] != field {
			t.Errorf("%s: %d %v", field, status, body)
		}
	}
	status, body, _ = do(t, app, "POST", "/webhooks/"+wid+"/"+c.Token, jsonBody(map[string]any{"content": "x", "allowed_mentions": map[string]any{"parse": []string{"users"}, "users": []string{"1"}}}), nil)
	if status != 400 || body["code"] != "invalid_allowed_mentions" {
		t.Errorf("allowed_mentions conflict %d %v", status, body)
	}
	status, body, _ = do(t, app, "POST", "/webhooks/"+wid, jsonBody(map[string]any{"content": "x"}), nil)
	if status != 401 {
		t.Errorf("no credential %d %v", status, body)
	}
}

func TestHTTPExecuteMultipart(t *testing.T) {
	w := newWorld(t)
	app := w.app()
	c := w.create(t, owner, roomA, "CI")
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("payload_json", `{"content":"report attached","embeds":[{"title":"Build","description":"ok"}]}`)
	for i, name := range []string{"a.txt", "b.txt"} {
		fw, _ := mw.CreateFormFile("files["+string(rune('0'+i))+"]", name)
		_, _ = fw.Write([]byte("data-" + name))
	}
	_ = mw.Close()
	status, body, _ := do(t, app, "POST", "/webhooks/"+id.Format(c.Webhook.ID)+"?wait=1", &buf, map[string]string{
		"Content-Type": mw.FormDataContentType(), "Authorization": "Webhook " + c.Token,
	})
	if status != 200 {
		t.Fatalf("multipart %d %v", status, body)
	}
	sent := w.msgs.sent[0]
	if sent.Content != "report attached" || len(sent.Embeds) != 1 || len(sent.Attachments) != 2 {
		t.Fatalf("sent %+v", sent)
	}
	if w.msgs.uploads[0] != "a.txt:data-a.txt" || w.msgs.uploads[1] != "b.txt:data-b.txt" {
		t.Errorf("uploads %v", w.msgs.uploads)
	}
}

func TestHTTPRateLimitAnswer(t *testing.T) {
	w := newWorld(t)
	app := w.app()
	c := w.create(t, owner, roomA, "CI")
	path := "/webhooks/" + id.Format(c.Webhook.ID) + "/" + c.Token
	for i := 0; i < 5; i++ {
		if status, _, _ := do(t, app, "POST", path, jsonBody(map[string]any{"content": "x"}), nil); status != 204 {
			t.Fatalf("send %d: %d", i, status)
		}
	}
	status, body, hdr := do(t, app, "POST", path, jsonBody(map[string]any{"content": "x"}), nil)
	if status != 429 || body["code"] != "rate_limited" || body["scope"] != "webhook" {
		t.Fatalf("429 %d %v", status, body)
	}
	if _, ok := body["retry_after"].(float64); !ok || hdr.Get("Retry-After") == "" || hdr.Get("X-RateLimit-Limit") != "5" || hdr.Get("X-RateLimit-Scope") != "webhook" {
		t.Errorf("headers %v body %v", hdr, body)
	}
}

func TestHTTPWebhookMessagesAndDelete(t *testing.T) {
	w := newWorld(t)
	app := w.app()
	c := w.create(t, owner, roomA, "CI")
	wid := id.Format(c.Webhook.ID)
	m, err := w.svc.Execute(context.Background(), c.Webhook.ID, Credential{Token: c.Token}, ExecuteInput{Content: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	mid := id.Format(m.ID)
	hdr := map[string]string{"Authorization": "Webhook " + c.Token}
	status, body, _ := do(t, app, "GET", "/webhooks/"+wid+"/messages/"+mid, nil, hdr)
	if status != 200 || body["plaintext"] != "v1" {
		t.Fatalf("get %d %v", status, body)
	}
	status, body, _ = do(t, app, "PATCH", "/webhooks/"+wid+"/"+c.Token+"/messages/"+mid, jsonBody(map[string]any{"content": "v2", "attachments": []map[string]string{{"id": "9"}}}), nil)
	if status != 200 || body["plaintext"] != "v2" {
		t.Fatalf("edit %d %v", status, body)
	}
	if keep := w.msgs.edits[0].Keep; keep == nil || len(*keep) != 1 || (*keep)[0] != "9" {
		t.Errorf("keep %v", keep)
	}
	status, body, _ = do(t, app, "GET", "/webhooks/"+wid+"/messages/1", nil, hdr)
	if status != 404 || body["code"] != "unknown_message" {
		t.Errorf("unknown message %d %v", status, body)
	}
	if status, _, _ := do(t, app, "DELETE", "/webhooks/"+wid+"/messages/"+mid, nil, hdr); status != 204 {
		t.Errorf("delete message %d", status)
	}
	// Anyone holding the URL may delete the webhook.
	if status, _, _ := do(t, app, "DELETE", "/webhooks/"+wid+"/"+c.Token, nil, nil); status != 204 {
		t.Errorf("delete by token %d", status)
	}
	if status, _, _ := do(t, app, "POST", "/webhooks/"+wid+"/"+c.Token, jsonBody(map[string]any{"content": "x"}), nil); status != 404 {
		t.Errorf("execute after delete %d", status)
	}
}

func TestWebhookCannotTargetPrivateThread(t *testing.T) {
	w := newWorld(t)
	app := w.app()
	hook := w.create(t, owner, roomA, "CI")
	url := "/webhooks/" + id.Format(hook.Webhook.ID)
	hdr := map[string]string{"Authorization": "Webhook " + hook.Token}
	w.rooms[threadA].ThreadPrivate = ptr(true)
	for _, method := range []string{"POST", "GET", "PATCH", "DELETE"} {
		path := url
		if method != "POST" {
			path += "/messages/123"
		}
		status, out, _ := do(t, app, method, path+"?thread_id="+id.Format(threadA), jsonBody(map[string]any{"content": "test"}), hdr)
		if status != 400 || out["code"] != "thread_not_in_room" {
			t.Errorf("%s: HTTP %d, code %v", method, status, out["code"])
		}
	}
	if len(w.msgs.sent) != 0 {
		t.Error("webhook sent to private thread")
	}
}
