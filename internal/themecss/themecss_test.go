package themecss

import (
	"errors"
	"strings"
	"testing"
)

// The same vectors live in web.strafe.chat/scripts/check-theme-css.mjs (npm run
// check:theme-css), which runs the client's copy of this rule; keep them in step.
var allowed = []string{
	``,
	`:root { --color-primary: #ff0000; }`,
	`.message { border-radius: 4px; background: linear-gradient(#000, #111); }`,
	`body { background-image: url(data:image/png;base64,iVBORw0KGgo=); }`,
	`body { background-image: url("data:image/webp;base64,AAAA"); }`,
	`body { background: URL( 'data:image/jpeg;base64,AAAA' ); }`,
	`.x { filter: url(#glow); }`,
	`.x::before { content: "\f007"; }`,
	`@media (max-width: 600px) { .x { display: none; } }`,
	`@keyframes spin { to { transform: rotate(1turn); } }`,
	`.sources { color: red; } /* src is a word, src( is a function */`,
	`@im/**/port "x.css";`, // a comment splits the at-keyword: two tokens, not @import
}

var refused = []string{
	`@import "https://evil.example/x.css";`,
	`@IMPORT url(x.css);`,
	`@\69mport "x.css";`,
	`@font-face { font-family: x; src: url(https://evil.example/f.woff2); }`,
	`input[value^="a"] { background: url(https://evil.example/?a); }`,
	`.x { background: url( https://evil.example ); }`,
	`.x { background: u\72l(https://evil.example); }`,
	`.x { background: \75 rl(https://evil.example); }`,
	`.x { background: url("//evil.example/x.png"); }`,
	`.x { background: url(data:image/svg+xml;utf8,<svg/>); }`,
	`.x { background: url(data:text/html,hi); }`,
	`.x { background: image-set("https://evil.example/x.png" 1x); }`,
	`.x { background: -webkit-image-set("https://evil.example/x.png" 1x); }`,
	`.x { background-image: src("https://evil.example/x.png"); }`,
	`.x { width: expression(alert(1)); }`,
	`.x { -moz-binding: url(x.xml#y); }`,
	`.x { behavior: url(x.htc); }`,
	`.x { cursor: url(https://evil.example/c.cur), auto; }`,
	`.x { background: url (https://evil.example); }`,
}

func TestCheck(t *testing.T) {
	for _, css := range allowed {
		if err := Check(css); err != nil {
			t.Errorf("refused %q: %v", css, err)
		}
	}
	for _, css := range refused {
		if err := Check(css); !errors.Is(err, ErrForbidden) {
			t.Errorf("allowed %q (%v)", css, err)
		}
	}
	if err := Check(strings.Repeat("a", MaxLength+1)); !errors.Is(err, ErrTooLong) {
		t.Errorf("too long: %v", err)
	}
	if err := Check("a\x00b"); !errors.Is(err, ErrInvalid) {
		t.Errorf("NUL: %v", err)
	}
}
