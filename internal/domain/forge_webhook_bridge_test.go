package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestExpandWebhookBridgeURL(t *testing.T) {
	cases := []struct {
		name     string
		template string
		orgID    string
		orgName  string
		want     string
		wantErr  bool
	}{
		{name: "empty template disables bridge", template: "", want: ""},
		{name: "org id placeholder", template: "https://bridge.example.com/{org_id}", orgID: "org-0123456789abcdef", want: "https://bridge.example.com/org-0123456789abcdef"},
		{name: "org slug placeholder", template: "https://bridge.example.com/{org}", orgName: "acme", want: "https://bridge.example.com/acme"},
		{name: "trailing slash after channel", template: "https://bridge.example.com/{org_id}/", orgID: "org-1", want: "https://bridge.example.com/org-1/"},
		{name: "plain channel", template: "https://bridge.example.com/acme", want: "https://bridge.example.com/acme"},
		{name: "unknown placeholder", template: "https://bridge.example.com/{repo}", wantErr: true},
		{name: "mixed known and unknown placeholder", template: "https://bridge.example.com/{org_id}/{owner}", orgID: "org-1", wantErr: true},
		{name: "dangling brace", template: "https://bridge.example.com/{org_id", orgID: "org-1", wantErr: true},
		{name: "multi segment path", template: "https://bridge.example.com/a/b", wantErr: true},
		{name: "bad channel charset", template: "https://bridge.example.com/acme.repo", wantErr: true},
		{name: "too long channel", template: "https://bridge.example.com/" + strings.Repeat("a", 65), wantErr: true},
		{name: "query rejected", template: "https://bridge.example.com/{org_id}?x=1", orgID: "org-1", wantErr: true},
		{name: "fragment rejected", template: "https://bridge.example.com/{org_id}#frag", orgID: "org-1", wantErr: true},
		{name: "userinfo rejected", template: "https://user:pass@bridge.example.com/{org_id}", orgID: "org-1", wantErr: true},
		{name: "missing host", template: "https:///{org_id}", orgID: "org-1", wantErr: true},
		{name: "empty org name leaves empty channel", template: "https://bridge.example.com/{org}", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ExpandWebhookBridgeURL(tc.template, tc.orgID, tc.orgName)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				if !errors.Is(err, ErrValidation) {
					t.Fatalf("err = %v, want ErrValidation", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
