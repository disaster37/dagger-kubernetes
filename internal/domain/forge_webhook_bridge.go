package domain

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// gohookbridgeChannelRe is gohookbridge's accepted channel path segment: a
// single [a-zA-Z0-9_-] run of at most 64 characters.
var gohookbridgeChannelRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// webhookBridgePlaceholderRe matches every brace-delimited lowercase token so
// unknown placeholders ({repo}, {owner}, ...) are rejected instead of being
// left in the URL.
var webhookBridgePlaceholderRe = regexp.MustCompile(`\{[a-z_]+\}`)

// ExpandWebhookBridgeURL substitutes {org_id} / {org} in template and returns
// the org's bridge channel URL. The result's path MUST be the single channel
// segment because gohookbridge only accepts /{channel}.
//
// An empty template returns "" (bridge disabled). Any unknown placeholder,
// dangling brace, multi-segment path, invalid channel charset, query, fragment
// or userinfo is rejected with ErrValidation.
func ExpandWebhookBridgeURL(template, orgID, orgName string) (string, error) {
	if strings.TrimSpace(template) == "" {
		return "", nil
	}
	for _, match := range webhookBridgePlaceholderRe.FindAllString(template, -1) {
		if match != "{org_id}" && match != "{org}" {
			return "", fmt.Errorf("%w: unknown webhook bridge placeholder %s (allowed: {org_id}, {org})", ErrValidation, match)
		}
	}
	expanded := strings.ReplaceAll(template, "{org_id}", orgID)
	expanded = strings.ReplaceAll(expanded, "{org}", orgName)
	if strings.ContainsAny(expanded, "{}") {
		return "", fmt.Errorf("%w: dangling brace in webhook bridge URL", ErrValidation)
	}
	u, err := url.Parse(expanded)
	if err != nil {
		return "", fmt.Errorf("%w: parse webhook bridge URL: %v", ErrValidation, err)
	}
	if u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%w: webhook bridge URL must be absolute with no userinfo, query, or fragment", ErrValidation)
	}
	channel := strings.Trim(u.Path, "/")
	if !gohookbridgeChannelRe.MatchString(channel) {
		return "", fmt.Errorf("%w: webhook bridge channel must be a single [a-zA-Z0-9_-]{1,64} segment", ErrValidation)
	}
	return expanded, nil
}
