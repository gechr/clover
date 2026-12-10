package comment_test

// clover:ignore-file - the table fixtures below embed clover: directives as
// test data, not real markers.

import (
	"testing"

	"github.com/gechr/clover/internal/comment"
	"github.com/stretchr/testify/require"
)

func TestRender(t *testing.T) {
	tests := []struct {
		name string
		path string
		line string
		body string
		want string
	}{
		{
			name: "hash line comment",
			path: "Dockerfile",
			line: "# clover: provider=github",
			body: "clover: provider=github repository=a/b",
			want: "# clover: provider=github repository=a/b",
		},
		{
			name: "preserves indentation",
			path: "x.py",
			line: "    # clover: a=1",
			body: "clover: a=1 b=2",
			want: "    # clover: a=1 b=2",
		},
		{
			name: "normalizes spacing after marker",
			path: "x.py",
			line: "#    clover: a=1",
			body: "clover: a=1",
			want: "# clover: a=1",
		},
		{
			name: "preserves trailing code before slash comment",
			path: "main.go",
			line: "code() // clover: a=1",
			body: "clover: a=1 b=2",
			want: "code() // clover: a=1 b=2",
		},
		{
			name: "html block comment",
			path: "index.html",
			line: "<!-- clover: a=1 -->",
			body: "clover: a=1 b=2",
			want: "<!-- clover: a=1 b=2 -->",
		},
		{
			name: "block comment normalizes inner spacing",
			path: "index.html",
			line: "<!--clover: a=1-->",
			body: "clover: a=1",
			want: "<!-- clover: a=1 -->",
		},
		{
			name: "block preserves trailing after close",
			path: "index.html",
			line: "<!-- clover: a=1 --> trailing",
			body: "clover: a=1",
			want: "<!-- clover: a=1 --> trailing",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := comment.For(tc.path).Render(tc.line, tc.body)
			require.True(t, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestRenderNoComment(t *testing.T) {
	got, ok := comment.For("main.go").Render("just code", "clover: a=1")
	require.False(t, ok)
	require.Equal(t, "just code", got)
}

func TestComment(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		indent string
		body   string
		want   string
	}{
		{
			name: "hash line marker",
			path: "Dockerfile",
			body: "clover: provider=auto",
			want: "# clover: provider=auto",
		},
		{
			name: "slash line marker",
			path: "main.go",
			body: "clover: provider=auto",
			want: "// clover: provider=auto",
		},
		{
			name:   "preserves indentation",
			path:   "ci.yaml",
			indent: "    ",
			body:   "clover: provider=auto",
			want:   "    # clover: provider=auto",
		},
		{
			name: "block-only format wraps in block pair",
			path: "index.html",
			body: "clover: provider=auto",
			want: "<!-- clover: provider=auto -->",
		},
		{
			name:   "block-only format keeps indentation",
			path:   "styles.css",
			indent: "  ",
			body:   "clover: provider=auto",
			want:   "  /* clover: provider=auto */",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := comment.For(tc.path).Comment(tc.indent, tc.body)
			require.True(t, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestCommentRoundTripsBody confirms a synthesized comment reads back through
// Body as the body it was built from - so an annotation clover writes is one it
// can later find.
func TestCommentRoundTripsBody(t *testing.T) {
	for _, path := range []string{"Dockerfile", "main.go", "index.html", "styles.css"} {
		t.Run(path, func(t *testing.T) {
			syntax := comment.For(path)
			line, ok := syntax.Comment("  ", "clover: provider=auto")
			require.True(t, ok)
			body, ok := syntax.Body(line)
			require.True(t, ok)
			require.Equal(t, "clover: provider=auto", trim(body))
		})
	}
}

// TestRenderRoundTripsBody confirms Render and Body are inverses: the body read
// back from a rendered line equals the body that was written.
func TestRenderRoundTripsBody(t *testing.T) {
	lines := map[string]string{
		"Dockerfile": "# clover: x=1",
		"main.go":    "code // clover: x=1",
		"index.html": "<!-- clover: x=1 -->",
		"styles.css": "/* clover: x=1 */",
	}
	for path, line := range lines {
		t.Run(path, func(t *testing.T) {
			syntax := comment.For(path)
			rendered, ok := syntax.Render(line, "clover: a=1 b=2")
			require.True(t, ok)
			body, ok := syntax.Body(rendered)
			require.True(t, ok)
			require.Equal(t, "clover: a=1 b=2", trim(body))
		})
	}
}

// trim removes the single leading/trailing space Render adds around a block
// body.
func trim(s string) string {
	if len(s) > 0 && s[0] == ' ' {
		s = s[1:]
	}
	if len(s) > 0 && s[len(s)-1] == ' ' {
		s = s[:len(s)-1]
	}
	return s
}
