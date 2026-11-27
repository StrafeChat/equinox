package webhooks

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// GitHub deliveries. A repository's or organization's webhook can point at a Strafe webhook as
// its Payload URL, either the webhook's own URL (a request carrying X-GitHub-Event is read as a
// GitHub delivery) or that URL with /github on the end, as Discord has it. Either content type
// GitHub offers works: application/json, or application/x-www-form-urlencoded with the JSON in
// `payload`. The token in the URL is the credential; GitHub's X-Hub-Signature-256 is not
// checked, because the webhook has no shared secret to check it against.
//
// Each supported event becomes one embed. The rest, and the noisy parts of supported ones
// (successful checks, pushes with no commits), are answered 200 {"posted": false, "reason"} so
// the delivery log on GitHub says why nothing appeared.

const (
	ghBodyRunes    = 500
	ghPushCommits  = 5
	ghCommitRunes  = 50
	ghTitleTrimmed = 240
)

// Colours from the default avatar palette.
var (
	ghGreen  = 0x3F8A5A
	ghBlue   = 0x2F6CAE
	ghViolet = 0x6A4FA3
	ghRed    = 0xB9443B
	ghOrange = 0xB8641A
	ghSlate  = 0x56626F
)

type ghUser struct {
	Login     string `json:"login"`
	HTMLURL   string `json:"html_url"`
	AvatarURL string `json:"avatar_url"`
}

type ghRepo struct {
	FullName string `json:"full_name"`
	HTMLURL  string `json:"html_url"`
}

type ghIssue struct {
	Number      int             `json:"number"`
	Title       string          `json:"title"`
	Body        string          `json:"body"`
	HTMLURL     string          `json:"html_url"`
	Merged      bool            `json:"merged"`
	PullRequest json.RawMessage `json:"pull_request"`
}

type ghComment struct {
	Body     string `json:"body"`
	HTMLURL  string `json:"html_url"`
	CommitID string `json:"commit_id"`
}

type ghCommit struct {
	ID      string `json:"id"`
	Message string `json:"message"`
	URL     string `json:"url"`
	Author  struct {
		Name     string `json:"name"`
		Username string `json:"username"`
	} `json:"author"`
}

type ghRun struct {
	Name         string `json:"name"`
	DisplayTitle string `json:"display_title"`
	HTMLURL      string `json:"html_url"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	HeadBranch   string `json:"head_branch"`
	CheckSuite   struct {
		HeadBranch string `json:"head_branch"`
	} `json:"check_suite"`
}

type ghEvent struct {
	Action      string     `json:"action"`
	Sender      *ghUser    `json:"sender"`
	Repository  *ghRepo    `json:"repository"`
	Ref         string     `json:"ref"`
	RefType     string     `json:"ref_type"`
	Created     bool       `json:"created"`
	Deleted     bool       `json:"deleted"`
	Forced      bool       `json:"forced"`
	Compare     string     `json:"compare"`
	Commits     []ghCommit `json:"commits"`
	Issue       *ghIssue   `json:"issue"`
	PullRequest *ghIssue   `json:"pull_request"`
	Discussion  *ghIssue   `json:"discussion"`
	Comment     *ghComment `json:"comment"`
	Review      *struct {
		State   string `json:"state"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
	} `json:"review"`
	Release *struct {
		TagName    string `json:"tag_name"`
		Name       string `json:"name"`
		Body       string `json:"body"`
		HTMLURL    string `json:"html_url"`
		Prerelease bool   `json:"prerelease"`
	} `json:"release"`
	Forkee      *ghRepo `json:"forkee"`
	Member      *ghUser `json:"member"`
	WorkflowRun *ghRun  `json:"workflow_run"`
	CheckRun    *ghRun  `json:"check_run"`
}

// gitHubPayload reads the delivery's JSON from either content type.
func gitHubPayload(c fiber.Ctx) ([]byte, error) {
	body := c.Body()
	if strings.HasPrefix(strings.ToLower(c.Get("Content-Type")), "application/x-www-form-urlencoded") {
		form, err := url.ParseQuery(string(body))
		if err != nil || form.Get("payload") == "" {
			return nil, errBadBody
		}
		return []byte(form.Get("payload")), nil
	}
	return body, nil
}

// GitHub is POST /webhooks/:id/:token/github, and what Execute hands a request that carries
// X-GitHub-Event.
func (h *Handler) GitHub(c fiber.Ctx) error {
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	cred, err := h.credential(c)
	if err != nil {
		return fail(c, err)
	}
	// The token is checked before anything is said about the payload.
	if _, err := h.svc.authenticate(c.Context(), wid, cred); err != nil {
		return fail(c, err)
	}
	event := strings.TrimSpace(c.Get("X-GitHub-Event"))
	if event == "" {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "missing X-GitHub-Event header", "code": "invalid_body"})
	}
	raw, err := gitHubPayload(c)
	if err != nil {
		return badJSON(c)
	}
	var ev ghEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return badJSON(c)
	}
	embed, reason := gitHubEmbed(event, &ev)
	if embed == nil {
		return c.JSON(fiber.Map{"posted": false, "event": event, "reason": reason})
	}
	thread, err := threadParam(c)
	if err != nil {
		return fail(c, err)
	}
	none, _ := messages.ParseAllowedMentions(json.RawMessage(`{"parse":[]}`))
	m, err := h.svc.Execute(c.Context(), wid, cred, ExecuteInput{
		Embeds: []messages.Embed{*embed}, AllowedMentions: none, ThreadID: thread,
	})
	if err != nil {
		return fail(c, err)
	}
	if !queryBool(c, "wait") {
		return c.SendStatus(http.StatusNoContent)
	}
	return c.JSON(h.msgs.MessageJSON(c.Context(), m, nil))
}

// gitHubEmbed turns one event into an embed, or says why it posts nothing.
func gitHubEmbed(event string, ev *ghEvent) (*messages.Embed, string) {
	if ev.Repository == nil {
		if event == "ping" {
			return nil, "ping received; events will post here"
		}
		return nil, "no repository in the payload"
	}
	repo := ev.Repository.FullName
	e := &messages.Embed{}
	if s := ev.Sender; s != nil && s.Login != "" {
		e.Author = &messages.EmbedAuthor{Name: s.Login, URL: httpsOnly(s.HTMLURL), IconURL: httpsOnly(s.AvatarURL)}
	}
	set := func(title, link string, colour int) {
		e.Title = trimRunes(title, ghTitleTrimmed)
		e.URL = httpsOnly(link)
		e.Color = &colour
	}
	notPosted := func() (*messages.Embed, string) {
		return nil, fmt.Sprintf("%s %q is not posted", event, ev.Action)
	}

	switch event {
	case "ping":
		return nil, "ping received; events will post here"

	case "push":
		if ev.Deleted || len(ev.Commits) == 0 {
			return nil, "push with no new commits"
		}
		branch := strings.TrimPrefix(strings.TrimPrefix(ev.Ref, "refs/heads/"), "refs/tags/")
		n := len(ev.Commits)
		title := fmt.Sprintf("[%s:%s] %d new commit%s", repo, branch, n, plural(n))
		if ev.Forced {
			title += " (force-pushed)"
		}
		link := ev.Compare
		if n == 1 {
			link = ev.Commits[0].URL
		}
		set(title, link, ghBlue)
		var b strings.Builder
		for i, cm := range ev.Commits {
			if i == ghPushCommits {
				fmt.Fprintf(&b, "\n…and %d more", n-ghPushCommits)
				break
			}
			if i > 0 {
				b.WriteByte('\n')
			}
			who := cm.Author.Username
			if who == "" {
				who = cm.Author.Name
			}
			first, _, _ := strings.Cut(cm.Message, "\n")
			sha := "`" + short(cm.ID) + "`"
			if u := httpsOnly(cm.URL); u != "" {
				sha = "[" + sha + "](" + u + ")"
			}
			fmt.Fprintf(&b, "%s %s - %s", sha, escapeMD(trimRunes(first, ghCommitRunes)), escapeMD(who))
		}
		e.Description = b.String()

	case "pull_request":
		pr := ev.PullRequest
		if pr == nil {
			return nil, "no pull request in the payload"
		}
		what := ""
		colour := ghGreen
		switch ev.Action {
		case "opened":
			what, e.Description = "Pull request opened", excerpt(pr.Body)
		case "reopened":
			what = "Pull request reopened"
		case "ready_for_review":
			what = "Pull request ready for review"
		case "closed":
			if pr.Merged {
				what, colour = "Pull request merged", ghViolet
			} else {
				what, colour = "Pull request closed", ghRed
			}
		default:
			return notPosted()
		}
		set(fmt.Sprintf("[%s] %s: #%d %s", repo, what, pr.Number, pr.Title), pr.HTMLURL, colour)

	case "issues":
		is := ev.Issue
		if is == nil {
			return nil, "no issue in the payload"
		}
		switch ev.Action {
		case "opened":
			set(fmt.Sprintf("[%s] Issue opened: #%d %s", repo, is.Number, is.Title), is.HTMLURL, ghGreen)
			e.Description = excerpt(is.Body)
		case "reopened":
			set(fmt.Sprintf("[%s] Issue reopened: #%d %s", repo, is.Number, is.Title), is.HTMLURL, ghGreen)
		case "closed":
			set(fmt.Sprintf("[%s] Issue closed: #%d %s", repo, is.Number, is.Title), is.HTMLURL, ghRed)
		default:
			return notPosted()
		}

	case "issue_comment":
		if ev.Action != "created" || ev.Issue == nil || ev.Comment == nil {
			return notPosted()
		}
		kind := "issue"
		if len(ev.Issue.PullRequest) > 0 && string(ev.Issue.PullRequest) != "null" {
			kind = "pull request"
		}
		set(fmt.Sprintf("[%s] New comment on %s #%d: %s", repo, kind, ev.Issue.Number, ev.Issue.Title), ev.Comment.HTMLURL, ghBlue)
		e.Description = excerpt(ev.Comment.Body)

	case "commit_comment":
		if ev.Action != "created" || ev.Comment == nil {
			return notPosted()
		}
		set(fmt.Sprintf("[%s] New comment on commit %s", repo, short(ev.Comment.CommitID)), ev.Comment.HTMLURL, ghBlue)
		e.Description = excerpt(ev.Comment.Body)

	case "pull_request_review":
		if ev.Action != "submitted" || ev.PullRequest == nil || ev.Review == nil {
			return notPosted()
		}
		pr := ev.PullRequest
		switch strings.ToLower(ev.Review.State) {
		case "approved":
			set(fmt.Sprintf("[%s] Pull request approved: #%d %s", repo, pr.Number, pr.Title), ev.Review.HTMLURL, ghGreen)
		case "changes_requested":
			set(fmt.Sprintf("[%s] Changes requested: #%d %s", repo, pr.Number, pr.Title), ev.Review.HTMLURL, ghOrange)
		default:
			if strings.TrimSpace(ev.Review.Body) == "" {
				return nil, "review with no text (its comments post as pull_request_review_comment)"
			}
			set(fmt.Sprintf("[%s] Pull request reviewed: #%d %s", repo, pr.Number, pr.Title), ev.Review.HTMLURL, ghBlue)
		}
		e.Description = excerpt(ev.Review.Body)

	case "pull_request_review_comment":
		if ev.Action != "created" || ev.PullRequest == nil || ev.Comment == nil {
			return notPosted()
		}
		set(fmt.Sprintf("[%s] New review comment on pull request #%d: %s", repo, ev.PullRequest.Number, ev.PullRequest.Title), ev.Comment.HTMLURL, ghBlue)
		e.Description = excerpt(ev.Comment.Body)

	case "create", "delete":
		kind := ev.RefType
		if kind != "branch" && kind != "tag" {
			return nil, "only branches and tags are posted"
		}
		if event == "create" {
			set(fmt.Sprintf("[%s] New %s created: %s", repo, kind, ev.Ref), ev.Repository.HTMLURL, ghGreen)
		} else {
			set(fmt.Sprintf("[%s] %s deleted: %s", repo, capitalize(kind), ev.Ref), ev.Repository.HTMLURL, ghSlate)
		}

	case "fork":
		if ev.Forkee == nil {
			return nil, "no fork in the payload"
		}
		set(fmt.Sprintf("[%s] Fork created: %s", repo, ev.Forkee.FullName), ev.Forkee.HTMLURL, ghSlate)

	case "watch":
		if ev.Action != "started" {
			return notPosted()
		}
		set(fmt.Sprintf("[%s] New star added", repo), ev.Repository.HTMLURL, ghSlate)

	case "release":
		r := ev.Release
		if ev.Action != "published" || r == nil {
			return notPosted()
		}
		name := r.Name
		if strings.TrimSpace(name) == "" {
			name = r.TagName
		}
		what := "New release published"
		if r.Prerelease {
			what = "New pre-release published"
		}
		set(fmt.Sprintf("[%s] %s: %s", repo, what, name), r.HTMLURL, ghViolet)
		e.Description = excerpt(r.Body)

	case "discussion":
		if ev.Action != "created" || ev.Discussion == nil {
			return notPosted()
		}
		set(fmt.Sprintf("[%s] New discussion #%d: %s", repo, ev.Discussion.Number, ev.Discussion.Title), ev.Discussion.HTMLURL, ghGreen)
		e.Description = excerpt(ev.Discussion.Body)

	case "discussion_comment":
		if ev.Action != "created" || ev.Discussion == nil || ev.Comment == nil {
			return notPosted()
		}
		set(fmt.Sprintf("[%s] New comment on discussion #%d: %s", repo, ev.Discussion.Number, ev.Discussion.Title), ev.Comment.HTMLURL, ghBlue)
		e.Description = excerpt(ev.Comment.Body)

	case "member":
		if ev.Action != "added" || ev.Member == nil {
			return notPosted()
		}
		set(fmt.Sprintf("[%s] New collaborator added: %s", repo, ev.Member.Login), ev.Member.HTMLURL, ghSlate)

	case "public":
		set(fmt.Sprintf("[%s] Repository made public", repo), ev.Repository.HTMLURL, ghGreen)

	case "workflow_run":
		// One message per finished workflow run, whatever its result.
		r := ev.WorkflowRun
		if ev.Action != "completed" || r == nil {
			return nil, "workflow runs post when they complete"
		}
		if r.Conclusion == "skipped" {
			return nil, "skipped workflow run"
		}
		title := fmt.Sprintf("[%s] %s %s", repo, r.Name, conclusionText(r.Conclusion))
		if r.HeadBranch != "" {
			title = fmt.Sprintf("[%s:%s] %s %s", repo, r.HeadBranch, r.Name, conclusionText(r.Conclusion))
		}
		set(title, r.HTMLURL, conclusionColour(r.Conclusion))
		e.Description = escapeMD(trimRunes(r.DisplayTitle, ghBodyRunes))

	case "check_run":
		// One per CI job: only the ones that need attention. workflow_run has every result.
		r := ev.CheckRun
		if ev.Action != "completed" || r == nil {
			return nil, "check runs post when they complete"
		}
		switch r.Conclusion {
		case "failure", "timed_out", "action_required", "startup_failure":
		default:
			return nil, "only failed check runs are posted; subscribe to workflow_run for every run's result"
		}
		title := fmt.Sprintf("[%s] Check %s: %s", repo, conclusionText(r.Conclusion), r.Name)
		if b := r.CheckSuite.HeadBranch; b != "" {
			title = fmt.Sprintf("[%s:%s] Check %s: %s", repo, b, conclusionText(r.Conclusion), r.Name)
		}
		set(title, r.HTMLURL, conclusionColour(r.Conclusion))

	default:
		return nil, "event not supported"
	}
	return e, ""
}

func conclusionText(c string) string {
	switch c {
	case "success":
		return "succeeded"
	case "failure":
		return "failed"
	case "cancelled":
		return "was cancelled"
	case "timed_out":
		return "timed out"
	case "action_required":
		return "needs action"
	case "startup_failure":
		return "failed to start"
	case "neutral":
		return "finished"
	}
	return "finished"
}

func conclusionColour(c string) int {
	switch c {
	case "success":
		return ghGreen
	case "failure", "timed_out", "startup_failure":
		return ghRed
	case "cancelled", "action_required":
		return ghOrange
	}
	return ghSlate
}

// excerpt is the start of a body of Markdown text, which GitHub's comments, issues and release
// notes already are.
func excerpt(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	return trimRunes(s, ghBodyRunes)
}

func trimRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

// escapeMD keeps a commit message or name from breaking the link markup around it.
func escapeMD(s string) string {
	return strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, "*", `\*`, "_", `\_`, "`", "\\`", "~", `\~`, "|", `\|`, "<", `\<`, ">", `\>`).Replace(s)
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// httpsOnly keeps a link only when it is an https URL (embed validation refuses anything else,
// and a delivery should not fail over one odd link).
func httpsOnly(s string) string {
	if u, err := url.Parse(s); err == nil && u.Scheme == "https" && u.Host != "" {
		return s
	}
	return ""
}
