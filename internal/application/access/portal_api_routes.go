package access

import (
	"regexp"
	"strings"
)

var (
	portalVersionedRouteCapability = regexp.MustCompile(
		`(?i)/(?:api/)?v[1-9][0-9]{0,2}(?:/[^\s<>"'\x60\[\]{}?#]*)?[?#][^\s<>"'\x60\[\]{}]*`,
	)
	portalVersionedAPIRoute = regexp.MustCompile(`^/(?:api/)?v[1-9][0-9]{0,2}(?:/[a-z][A-Za-z0-9_-]{0,39}){2,12}/?$`)
	portalAPINamespace      = regexp.MustCompile(`^/(?:api/)?v[1-9][0-9]{0,2}/?$`)
	portalAPINamespaceField = regexp.MustCompile(
		`(?i)^\s*(?:[-*]\s*)?(?:API\s+(?:Prefix|Namespace|Base\s+Path)|API\s*前缀|接口前缀)\s*[:：]`,
	)
	portalHTTPMethod = regexp.MustCompile(
		`(?:^|[ \t|\x60])(?:GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)(?:$|[ \t|\x60])`,
	)
	portalURLField    = regexp.MustCompile(`(?im)^\s*(?:[-*]\s*)?(?:URL|URI|Path|接口路径)\s*[:：]`)
	portalMethodField = regexp.MustCompile(
		`(?im)^\s*(?:[-*]\s*)?(?:Method|HTTP Method|方法|请求方法)\s*[:：]\s*\x60?` +
			`(?:GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\b`,
	)
)

// A generic absolute path cannot establish that it is an API route. This
// deliberately narrow opt-in requires a plain ASCII versioned route (with an
// optional /api prefix), two named segments and an explicit HTTP method in the
// same line or bounded URL/method paragraph. A version-only namespace requires
// an explicit API-prefix field instead. Encoded text, filesystem roots, broker namespaces,
// secrets, traversal, filename extensions and identifier-like segments remain
// on the ordinary redaction path. Nothing is fetched or resolved from a route.
func documentedPortalAPIRoute(original string, view portalTextView, match []int) bool {
	if len(match) < 4 || match[3] < 0 {
		return false
	}
	return documentedPortalAPIRouteSpan(original, view, match[3], match[1])
}

func documentedPortalAPIRouteSpan(original string, view portalTextView, start, end int) bool {
	// portalLocation includes closing Markdown backticks in its destination
	// match. They remain untouched only when the preceding literal is proven.
	for end > start && view.text[end-1] == '`' {
		end--
	}
	route := view.text[start:end]
	a, b := view.sourceRange(start, end)
	if original[a:b] != route { // no encoded workaround of containment
		return false
	}
	lineStart := strings.LastIndex(view.text[:start], "\n") + 1
	lineEnd := len(view.text)
	if next := strings.IndexByte(view.text[end:], '\n'); next >= 0 {
		lineEnd = end + next
	}
	line := view.text[lineStart:lineEnd]
	if portalAPINamespace.MatchString(route) {
		return len(line) <= 2048 && portalAPINamespaceField.MatchString(line[:start-lineStart])
	}
	if !portalVersionedAPIRoute.MatchString(route) {
		return false
	}
	segments := strings.Split(strings.Trim(route, "/"), "/")
	if segments[0] == "api" {
		segments = segments[1:] // only the explicit namespace prefix is exempt
	}
	for _, segment := range segments[1:] {
		if len(segment) >= 16 && strings.Trim(segment, "0123456789abcdefABCDEF") == "" {
			return false
		}
		switch strings.ToLower(segment) {
		case "api", "r", "file", "files", "resource", "resources", "storage", "preview", "download",
			"attachment", "attachments", "upload", "uploads", "cos", "s3", "backend", "local",
			"etc", "home", "root", "var", "tmp", "mnt", "proc", "sys", "dev", "app",
			"token", "secret", "password", "credentials", "auth", "oauth":
			return false
		}
		// Route actions may contain short version numbers; long digit runs,
		// UUIDs, digests and opaque capability-looking tokens are not actions.
		if strings.Count(segment, "-") >= 3 {
			return false
		}
		run := 0
		for _, r := range segment {
			if r >= '0' && r <= '9' {
				run++
				if run >= 4 {
					return false
				}
			} else {
				run = 0
			}
		}
	}
	if len(line) <= 2048 && portalHTTPMethod.MatchString(line) {
		return true
	}
	paragraphStart := strings.LastIndex(view.text[:start], "\n\n") + 2
	if paragraphStart == 1 {
		paragraphStart = 0
	}
	paragraphEnd := len(view.text)
	if next := strings.Index(view.text[end:], "\n\n"); next >= 0 {
		paragraphEnd = end + next
	}
	paragraph := view.text[paragraphStart:paragraphEnd]
	return len(paragraph) <= 1024 && portalURLField.MatchString(paragraph) &&
		portalMethodField.MatchString(paragraph)
}
