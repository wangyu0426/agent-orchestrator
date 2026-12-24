package domain

import "testing"

func TestParseTaskIssueRef(t *testing.T) {
	for id, want := range map[IssueID]string{
		"github:acme/app#7":                     "github:github.com/acme/app#7",
		"github:Acme/App#7":                     "github:github.com/acme/app#7",
		"gitlab:grp/sub/app#3":                  "gitlab:gitlab.com/grp/sub/app#3",
		"gitlab:Grp/App#3@Git.Example.com:8443": "gitlab:git.example.com:8443/grp/app#3",
	} {
		ref, ok := ParseTaskIssueRef(id)
		if !ok || ref.Key() != want {
			t.Errorf("ParseTaskIssueRef(%q) = %q, %v; want %q", id, ref.Key(), ok, want)
		}
	}
	for _, id := range []IssueID{
		"", "7", "#7", "acme/app#7", "https://github.com/acme/app/issues/7", "linear:ENG-7", "github:app#7",
		"github:acme/app", "github:acme/app#0", "github:acme/app#-1", "github:acme/app#+7", "github:acme/app#07",
		"github:acme/app#x", "github:a/b/c#7", "github:acme/app.git#7", "gitlab:grp/app#3@", "github:acme/../app#7",
	} {
		if ref, ok := ParseTaskIssueRef(id); ok {
			t.Errorf("ParseTaskIssueRef(%q) = %q, want rejected", id, ref.Key())
		}
	}
}
