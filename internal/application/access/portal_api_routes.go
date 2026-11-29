package access

import (
	"regexp"
	"strings"
)

var (
	portalVersionedRouteCapability = regexp.MustCompile(
		`(?i)/(?:api/)?v[1-9][0-9]{0,2}(?:/[^\s<>"'\x60\[\]{}?#]*)?[?#][^\s<>"'\x60\[\]{}]*`,
	)
	portalVersionedAPIRoute       = regexp.MustCompile(`^/v[1-9][0-9]{0,2}(?:/[a-z][A-Za-z0-9_-]{0,39}){2,12}/$`)
	portalAPINamespace            = regexp.MustCompile(`^/(?:api/)?v[1-9][0-9]{0,2}/?$`)
	portalAPINamespaceDeclaration = regexp.MustCompile(
		`(?i)^\s*(?:[-*]\s*)?(?:API\s+(?:Prefix|Namespace|Base\s+Path)|API\s*前缀|接口前缀)\s*[:：][ \t]*` +
			`(?:\x60(/(?:api/)?v[1-9][0-9]{0,2}/?)\x60|(/(?:api/)?v[1-9][0-9]{0,2}/?))[ \t\r]*$`,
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
// deliberately narrow opt-in retains the existing full-route grammar: /vN,
// two named segments, a trailing slash and an explicit HTTP method. A separate
// version-only namespace requires a complete explicit API-prefix declaration.
// Encoded text, filesystem roots, broker namespaces,
// secrets, traversal, filename extensions and identifier-like segments remain
// on the ordinary redaction path. Nothing is fetched or resolved from a route.
func documentedPortalAPIRoute(original string, view portalTextView, match []int) bool {
	if len(match) < 4 || match[3] < 0 {
		return false
	}
	return documentedPortalPathSpan(original, view, match[3], match[1], false)
}

func documentedPortalAPINamespaceSpan(original string, view portalTextView, start, end int) bool {
	return documentedPortalPathSpan(original, view, start, end, true)
}

func documentedPortalPathSpan(original string, view portalTextView, start, end int, namespaceOnly bool) bool {
	// portalLocation includes closing Markdown backticks in its destination
	// match. They remain untouched only when the preceding literal is proven.
	for end > start && view.text[end-1] == '`' {
		end--
	}
	route := view.text[start:end]
	namespace := portalAPINamespace.MatchString(route)
	if namespaceOnly && !namespace || !namespace && !portalVersionedAPIRoute.MatchString(route) {
		return false
	}
	a, b := view.sourceRange(start, end)
	if original[a:b] != route { // no encoded workaround of containment
		return false
	}
	if namespace {
		return documentedPortalNamespaceDeclaration(original, a, b, route)
	}
	lineStart := strings.LastIndex(view.text[:start], "\n") + 1
	lineEnd := len(view.text)
	if next := strings.IndexByte(view.text[end:], '\n'); next >= 0 {
		lineEnd = end + next
	}
	line := view.text[lineStart:lineEnd]
	segments := strings.Split(strings.Trim(route, "/"), "/")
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

// Validate the entire original field, not a detection-view prefix. A bracket,
// encoded or invisible suffix must not turn a resource value into a namespace.
func documentedPortalNamespaceDeclaration(original string, start, end int, namespace string) bool {
	lineStart := strings.LastIndex(original[:start], "\n") + 1
	lineEnd := len(original)
	if next := strings.IndexByte(original[end:], '\n'); next >= 0 {
		lineEnd = end + next
	}
	line := original[lineStart:lineEnd]
	if len(line) > 2048 {
		return false
	}
	match := portalAPINamespaceDeclaration.FindStringSubmatchIndex(line)
	if match == nil {
		return false
	}
	for _, pair := range [][2]int{{match[2], match[3]}, {match[4], match[5]}} {
		if pair[0] >= 0 && lineStart+pair[0] == start && lineStart+pair[1] == end &&
			line[pair[0]:pair[1]] == namespace {
			return true
		}
	}
	return false
}
