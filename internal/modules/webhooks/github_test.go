package webhooks

import (
	"net/url"
	"strings"
	"testing"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

const ghSender = `"sender":{"login":"octo","html_url":"https://github.com/octo","avatar_url":"https://avatars.githubusercontent.com/u/1?v=4"}`
const ghRepository = `"repository":{"full_name":"StrafeChat/desktop","html_url":"https://github.com/StrafeChat/desktop"}`

func ghHeaders(event, contentType string) map[string]string {
	return map[string]string{"X-GitHub-Event": event, "Content-Type": contentType, "User-Agent": "GitHub-Hookshot/test"}
}

func formPayload(json string) *strings.Reader {
	return strings.NewReader(url.Values{"payload": {json}}.Encode())
}

// GitHub's deliveries reach the webhook's own URL (JSON or form-encoded) and the /github form.
func TestGitHubDeliveries(t *testing.T) {
	w := newWorld(t)
	app := w.app()
	c := w.create(t, owner, roomA, "GitHub")
	base := "/webhooks/" + id.Format(c.Webhook.ID) + "/" + c.Token

	// A successful check run (the delivery that used to fail as invalid JSON / empty message)
	// is answered, not posted, in both content types.
	checkOK := `{"action":"completed","check_run":{"name":"build (windows-latest)","html_url":"https://github.com/StrafeChat/desktop/actions/runs/1/job/2","conclusion":"success","check_suite":{"head_branch":"v1.7.0"}},` + ghRepository + `,` + ghSender + `}`
	status, body, _ := do(t, app, "POST", base, formPayload(checkOK), ghHeaders("check_run", "application/x-www-form-urlencoded"))
	if status != 200 || body["posted"] != false || !strings.Contains(body["reason"].(string), "workflow_run") {
		t.Fatalf("form check_run success %d %v", status, body)
	}
	status, body, _ = do(t, app, "POST", base, strings.NewReader(checkOK), ghHeaders("check_run", "application/json"))
	if status != 200 || body["posted"] != false {
		t.Fatalf("json check_run success %d %v", status, body)
	}
	if len(w.msgs.sent) != 0 {
		t.Fatalf("posted %d messages for ignored events", len(w.msgs.sent))
	}

	// A failed one posts, through either URL.
	checkBad := strings.Replace(checkOK, `"success"`, `"failure"`, 1)
	status, body, _ = do(t, app, "POST", base+"/github", strings.NewReader(checkBad), ghHeaders("check_run", "application/json"))
	if status != 204 {
		t.Fatalf("check_run failure %d %v", status, body)
	}
	e := w.msgs.sent[0].Embeds[0]
	if e.Title != "[StrafeChat/desktop:v1.7.0] Check failed: build (windows-latest)" || *e.Color != ghRed || e.Author == nil || e.Author.Name != "octo" {
		t.Errorf("check_run embed %+v", e)
	}
	if am := w.msgs.sent[0].AllowedMentions; am == nil || len(am.Parse) != 0 {
		t.Errorf("mentions %+v", am)
	}

	// A push lists its commits, escaped, through the plain URL with form encoding.
	push := `{"ref":"refs/heads/main","compare":"https://github.com/StrafeChat/desktop/compare/a...b","commits":[` +
		`{"id":"c38c0e362d5032a83c9a4698ed7e1de9b9e4c0ab","message":"Release *1.7.0*\n\nbody","url":"https://github.com/StrafeChat/desktop/commit/c38c0e3","author":{"name":"Bryden","username":"bryden"}},` +
		`{"id":"0123456789abcdef","message":"[docs] fix","url":"https://github.com/StrafeChat/desktop/commit/0123456","author":{"name":"Someone"}}` +
		`],` + ghRepository + `,` + ghSender + `}`
	status, _, _ = do(t, app, "POST", base, formPayload(push), ghHeaders("push", "application/x-www-form-urlencoded"))
	if status != 204 {
		t.Fatalf("push %d", status)
	}
	e = w.msgs.sent[1].Embeds[0]
	if e.Title != "[StrafeChat/desktop:main] 2 new commits" || e.URL != "https://github.com/StrafeChat/desktop/compare/a...b" {
		t.Errorf("push embed %+v", e)
	}
	want := "[`c38c0e3`](https://github.com/StrafeChat/desktop/commit/c38c0e3) Release \\*1.7.0\\* - bryden\n" +
		"[`0123456`](https://github.com/StrafeChat/desktop/commit/0123456) \\[docs\\] fix - Someone"
	if e.Description != want {
		t.Errorf("push description\n%q\nwant\n%q", e.Description, want)
	}

	// ping and unsupported events say why nothing appeared; a wrong token is still refused.
	status, body, _ = do(t, app, "POST", base, strings.NewReader(`{"zen":"Keep it simple.","hook_id":1}`), ghHeaders("ping", "application/json"))
	if status != 200 || body["posted"] != false || !strings.Contains(body["reason"].(string), "ping") {
		t.Errorf("ping %d %v", status, body)
	}
	status, body, _ = do(t, app, "POST", base, strings.NewReader(`{`+ghRepository+`}`), ghHeaders("deployment_status", "application/json"))
	if status != 200 || body["reason"] != "event not supported" {
		t.Errorf("unsupported %d %v", status, body)
	}
	status, body, _ = do(t, app, "POST", "/webhooks/"+id.Format(c.Webhook.ID)+"/swh_wrong", strings.NewReader(checkBad), ghHeaders("check_run", "application/json"))
	if status != 401 || body["code"] != "invalid_webhook_token" {
		t.Errorf("bad token %d %v", status, body)
	}
	status, body, _ = do(t, app, "POST", base, strings.NewReader("payload=%ZZ"), ghHeaders("push", "application/x-www-form-urlencoded"))
	if status != 400 || body["code"] != "invalid_body" {
		t.Errorf("bad form %d %v", status, body)
	}
	if len(w.msgs.sent) != 2 {
		t.Errorf("sent %d messages, want 2", len(w.msgs.sent))
	}
}

func TestGitHubEmbedEvents(t *testing.T) {
	repo := &ghRepo{FullName: "o/r", HTMLURL: "https://github.com/o/r"}
	cases := []struct {
		event string
		ev    ghEvent
		title string
		desc  string
	}{
		{"pull_request", ghEvent{Action: "opened", PullRequest: &ghIssue{Number: 5, Title: "Add x", Body: "Fixes @everyone", HTMLURL: "https://github.com/o/r/pull/5"}}, "[o/r] Pull request opened: #5 Add x", "Fixes @everyone"},
		{"pull_request", ghEvent{Action: "closed", PullRequest: &ghIssue{Number: 5, Title: "Add x", Merged: true}}, "[o/r] Pull request merged: #5 Add x", ""},
		{"issues", ghEvent{Action: "closed", Issue: &ghIssue{Number: 9, Title: "Bug"}}, "[o/r] Issue closed: #9 Bug", ""},
		{"issue_comment", ghEvent{Action: "created", Issue: &ghIssue{Number: 5, Title: "Add x", PullRequest: []byte(`{"url":"x"}`)}, Comment: &ghComment{Body: "lgtm"}}, "[o/r] New comment on pull request #5: Add x", "lgtm"},
		{"release", ghEvent{Action: "published", Release: &struct {
			TagName    string `json:"tag_name"`
			Name       string `json:"name"`
			Body       string `json:"body"`
			HTMLURL    string `json:"html_url"`
			Prerelease bool   `json:"prerelease"`
		}{TagName: "v1.7.0"}}, "[o/r] New release published: v1.7.0", ""},
		{"create", ghEvent{RefType: "tag", Ref: "v1.7.0"}, "[o/r] New tag created: v1.7.0", ""},
		{"workflow_run", ghEvent{Action: "completed", WorkflowRun: &ghRun{Name: "Release", Conclusion: "success", HeadBranch: "v1.7.0", DisplayTitle: "Release 1.7.0"}}, "[o/r:v1.7.0] Release succeeded", "Release 1.7.0"},
		{"watch", ghEvent{Action: "started"}, "[o/r] New star added", ""},
	}
	for _, tc := range cases {
		tc.ev.Repository = repo
		e, reason := gitHubEmbed(tc.event, &tc.ev)
		if e == nil {
			t.Errorf("%s: not posted (%s)", tc.event, reason)
			continue
		}
		if e.Title != tc.title || e.Description != tc.desc || e.Color == nil {
			t.Errorf("%s: %q %q", tc.event, e.Title, e.Description)
		}
	}
	for _, tc := range []struct {
		event string
		ev    ghEvent
	}{
		{"push", ghEvent{Deleted: true}},
		{"pull_request", ghEvent{Action: "labeled", PullRequest: &ghIssue{}}},
		{"workflow_run", ghEvent{Action: "requested", WorkflowRun: &ghRun{}}},
		{"check_run", ghEvent{Action: "completed", CheckRun: &ghRun{Conclusion: "skipped"}}},
		{"star", ghEvent{Action: "created"}},
	} {
		tc.ev.Repository = repo
		if e, _ := gitHubEmbed(tc.event, &tc.ev); e != nil {
			t.Errorf("%s %s posted %q", tc.event, tc.ev.Action, e.Title)
		}
	}
}

// What the translator builds passes the same embed checks a webhook's own embeds do, even at
// its longest.
func TestGitHubEmbedsAreValid(t *testing.T) {
	long := strings.Repeat("ẞ*[x]", 2000)
	var commits []ghCommit
	for i := 0; i < 40; i++ {
		commits = append(commits, ghCommit{ID: strings.Repeat("a", 40), Message: long, URL: "https://github.com/o/r/commit/a"})
	}
	ev := ghEvent{
		Action: "opened", Repository: &ghRepo{FullName: long, HTMLURL: "https://github.com/o/r"},
		Sender: &ghUser{Login: "octo", HTMLURL: "https://github.com/octo", AvatarURL: "https://avatars.githubusercontent.com/u/1?v=4"},
		Ref:    "refs/heads/" + long, Compare: "https://github.com/o/r/compare/a...b", Commits: commits,
		PullRequest: &ghIssue{Number: 1, Title: long, Body: long, HTMLURL: "javascript:alert(1)"},
	}
	for _, event := range []string{"push", "pull_request"} {
		e, reason := gitHubEmbed(event, &ev)
		if e == nil {
			t.Fatalf("%s not posted: %s", event, reason)
		}
		if _, err := messages.NormalizeEmbeds([]messages.Embed{*e}, nil); err != nil {
			t.Errorf("%s: %v", event, err)
		}
		if event == "pull_request" && e.URL != "" {
			t.Errorf("non-https link kept: %q", e.URL)
		}
	}
}
