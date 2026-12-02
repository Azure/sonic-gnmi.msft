// Package pathallowlist implements parsing and matching of a default-deny
// gNMI path allowlist policy. The policy is a plain text file with one
// "TARGET /path/to/subtree" entry per line, e.g.:
//
//	# comment
//	COUNTERS_DB /COUNTERS/Ethernet*
//	STATE_DB /TRANSCEIVER_INFO
//	OTHERS /proc/uptime
//
// TARGET is matched exactly against the request target; there is no target
// wildcard. Every entry names at least one path element, so a whole target
// can never be allowed by accident. Path elements are matched by name: "*"
// matches any element, and a trailing "*" acts as a prefix glob (e.g.
// "Ethernet*" matches "Ethernet0"), mirroring the wildcard forms accepted by
// the SONiC data clients.
//
// Matching is by containment: a request is allowed only when some entry
// covers the entire request path, i.e. the request is the entry itself or a
// descendant of it. A request for an ancestor of an allowed subtree, or one
// whose wildcard is broader than the entry, is denied. A nil or empty policy
// denies everything.
//
// This package is pure (no CGO, gRPC, or file I/O); callers normalize the
// request and translate a denial into a transport-level error.
package pathallowlist

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

const wildcard = "*"

// forbiddenChars are rejected in policy and request element names. They are
// Redis glob metacharacters (other than "*") or gNMI path key syntax, and
// would let a request match more than its literal name suggests.
const forbiddenChars = "?[]\\"

// Path is a normalized request path to match against the policy.
type Path struct {
	Target string
	Elems  []string
}

type entry struct {
	target string
	elems  []string
}

// String renders an entry in the policy file format, for logging.
func (e entry) String() string {
	return e.target + " /" + strings.Join(e.elems, "/")
}

// Policy is an immutable set of allowed paths. A nil *Policy allows nothing.
type Policy struct {
	entries []entry
}

// Parse reads allowlist entries from r. Blank lines and lines starting with
// "#" are ignored.
func Parse(r io.Reader) (*Policy, error) {
	p := &Policy{}
	scanner := bufio.NewScanner(r)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("line %d: expected 'TARGET PATH', got %q", lineNum, line)
		}
		target := fields[0]
		if strings.ContainsAny(target, wildcard+"/"+forbiddenChars) {
			return nil, fmt.Errorf("line %d: invalid target %q: wildcards and '/' are not allowed", lineNum, target)
		}
		elems, err := parsePath(fields[1])
		if err != nil {
			return nil, fmt.Errorf("line %d: invalid path %q: %v", lineNum, fields[1], err)
		}
		p.entries = append(p.entries, entry{target: target, elems: elems})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return p, nil
}

// parsePath splits "/a/b/c" into element names. At least one element is
// required: "/" would allow an entire target.
func parsePath(s string) ([]string, error) {
	if !strings.HasPrefix(s, "/") {
		return nil, fmt.Errorf("path must start with '/'")
	}
	if s == "/" {
		return nil, fmt.Errorf("allowing an entire target is not supported")
	}
	elems := strings.Split(s[1:], "/")
	for _, elem := range elems {
		if elem == "" {
			return nil, fmt.Errorf("empty element")
		}
		if strings.ContainsAny(elem, forbiddenChars) {
			return nil, fmt.Errorf("element %q contains one of %q; use element names only", elem, forbiddenChars)
		}
		if i := strings.Index(elem, wildcard); i >= 0 && i != len(elem)-1 {
			return nil, fmt.Errorf("element %q: '*' is only supported as a trailing glob", elem)
		}
	}
	return elems, nil
}

// Len returns the number of policy entries.
func (p *Policy) Len() int {
	if p == nil {
		return 0
	}
	return len(p.entries)
}

// Allow reports whether the request path is covered by the policy. On a
// match it returns the matching entry in policy file format, for server-side
// logging.
func (p *Policy) Allow(req Path) (string, bool) {
	if p == nil || req.Target == "" || !validRequestElems(req.Elems) {
		return "", false
	}
	for _, e := range p.entries {
		if e.target == req.Target && covers(e.elems, req.Elems) {
			return e.String(), true
		}
	}
	return "", false
}

func validRequestElems(elems []string) bool {
	for _, elem := range elems {
		if elem == "" || strings.ContainsAny(elem, forbiddenChars) {
			return false
		}
	}
	return true
}

// covers reports whether the request path lies within the entry subtree:
// the request is at least as deep as the entry and each entry element
// covers the corresponding request element.
func covers(entry, req []string) bool {
	if len(req) < len(entry) {
		return false
	}
	for i, e := range entry {
		if !elemCovers(e, req[i]) {
			return false
		}
	}
	return true
}

// elemCovers reports whether every name matched by request element r is also
// matched by entry element e. Unlike the blacklist, matching is one-way: a
// request wildcard must not be broader than the entry, so "Ethernet*" covers
// "Ethernet0" and "Ethernet1*" but neither "Ether*" nor "*".
func elemCovers(e, r string) bool {
	if e == wildcard || e == r {
		return true
	}
	if strings.HasSuffix(e, wildcard) {
		return strings.HasPrefix(r, e[:len(e)-1])
	}
	return false
}
