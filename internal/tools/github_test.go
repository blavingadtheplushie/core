package tools

import "testing"

func TestGitHubSearchQuery(t *testing.T) {
	tests := []struct {
		name       string
		searchType string
		query      string
		want       string
	}{
		{name: "issue search gets default qualifier", searchType: "issues", query: "repo:oven-sh/bun author:mageekguy", want: "repo:oven-sh/bun author:mageekguy is:issue"},
		{name: "explicit issue qualifier is preserved", searchType: "issues", query: "repo:cli/cli is:issue bug", want: "repo:cli/cli is:issue bug"},
		{name: "pull request qualifier is preserved", searchType: "issues", query: "repo:cli/cli is:pull-request bug", want: "repo:cli/cli is:pull-request bug"},
		{name: "qualifier matching is case insensitive", searchType: "issues", query: "repo:cli/cli IS:PULL-REQUEST bug", want: "repo:cli/cli IS:PULL-REQUEST bug"},
		{name: "surrounding whitespace is trimmed when adding qualifier", searchType: "issues", query: "  repo:cli/cli bug  ", want: "repo:cli/cli bug is:issue"},
		{name: "repository search is unchanged", searchType: "repositories", query: "language:go stars:>500 slack bot", want: "language:go stars:>500 slack bot"},
		{name: "code search is unchanged", searchType: "code", query: "repo:cli/cli is:issue", want: "repo:cli/cli is:issue"},
		{name: "user search is unchanged", searchType: "users", query: "blavingad", want: "blavingad"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := githubSearchQuery(tt.searchType, tt.query); got != tt.want {
				t.Fatalf("githubSearchQuery(%q, %q) = %q, want %q", tt.searchType, tt.query, got, tt.want)
			}
		})
	}
}
