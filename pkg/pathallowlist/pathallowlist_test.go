package pathallowlist

import (
	"strings"
	"testing"
)

func mustParse(t *testing.T, s string) *Policy {
	t.Helper()
	p, err := Parse(strings.NewReader(s))
	if err != nil {
		t.Fatalf("Parse(%q) failed: %v", s, err)
	}
	return p
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"one field":          "COUNTERS_DB",
		"three fields":       "COUNTERS_DB /COUNTERS extra",
		"wildcard target":    "* /COUNTERS",
		"glob target":        "COUNTERS* /COUNTERS",
		"slash target":       "COUNTERS_DB/asic0 /COUNTERS",
		"relative path":      "COUNTERS_DB COUNTERS",
		"whole target":       "COUNTERS_DB /",
		"empty element":      "COUNTERS_DB /COUNTERS//Ethernet0",
		"trailing slash":     "COUNTERS_DB /COUNTERS/",
		"mid-element glob":   "COUNTERS_DB /COUNTERS/Eth*0",
		"leading glob":       "COUNTERS_DB /COUNTERS/*0",
		"question mark":      "COUNTERS_DB /COUNTERS/Ethernet?",
		"bracket":            "COUNTERS_DB /COUNTERS/Ethernet[0]",
		"backslash":          `COUNTERS_DB /COUNTERS/Ethernet\*`,
		"error after a good": "STATE_DB /PORT_TABLE\nCOUNTERS_DB /",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(strings.NewReader(in)); err == nil {
				t.Errorf("Parse(%q) succeeded, want error", in)
			}
		})
	}
}

func TestParseSkipsCommentsAndBlankLines(t *testing.T) {
	p := mustParse(t, "# header\n\n  \nSTATE_DB /PORT_TABLE\n  # indented comment\nOTHERS /proc/uptime\n")
	if p.Len() != 2 {
		t.Fatalf("Len() = %d, want 2", p.Len())
	}
}

func TestNilAndEmptyPolicyDenyAll(t *testing.T) {
	req := Path{Target: "STATE_DB", Elems: []string{"PORT_TABLE"}}
	var nilPolicy *Policy
	if nilPolicy.Len() != 0 {
		t.Errorf("nil Len() = %d, want 0", nilPolicy.Len())
	}
	if _, ok := nilPolicy.Allow(req); ok {
		t.Error("nil policy allowed a request")
	}
	if _, ok := mustParse(t, "# nothing\n").Allow(req); ok {
		t.Error("empty policy allowed a request")
	}
}

func TestAllow(t *testing.T) {
	p := mustParse(t, `
COUNTERS_DB /COUNTERS/Ethernet*
COUNTERS_DB /PERIODIC_WATERMARKS
STATE_DB /TRANSCEIVER_INFO
STATE_DB /FAN_INFO/*/speed
OTHERS /proc/uptime
`)
	cases := []struct {
		name  string
		req   Path
		allow bool
		entry string
	}{
		{"exact table", Path{"STATE_DB", []string{"TRANSCEIVER_INFO"}}, true, "STATE_DB /TRANSCEIVER_INFO"},
		{"descendant key", Path{"STATE_DB", []string{"TRANSCEIVER_INFO", "Ethernet0"}}, true, "STATE_DB /TRANSCEIVER_INFO"},
		{"descendant field", Path{"STATE_DB", []string{"TRANSCEIVER_INFO", "Ethernet0", "model"}}, true, "STATE_DB /TRANSCEIVER_INFO"},
		{"glob covers concrete", Path{"COUNTERS_DB", []string{"COUNTERS", "Ethernet0"}}, true, "COUNTERS_DB /COUNTERS/Ethernet*"},
		{"glob covers same glob", Path{"COUNTERS_DB", []string{"COUNTERS", "Ethernet*"}}, true, "COUNTERS_DB /COUNTERS/Ethernet*"},
		{"glob covers narrower glob", Path{"COUNTERS_DB", []string{"COUNTERS", "Ethernet1*", "Queues"}}, true, "COUNTERS_DB /COUNTERS/Ethernet*"},
		{"star covers concrete", Path{"STATE_DB", []string{"FAN_INFO", "fan1", "speed"}}, true, "STATE_DB /FAN_INFO/*/speed"},
		{"star covers star", Path{"STATE_DB", []string{"FAN_INFO", "*", "speed"}}, true, "STATE_DB /FAN_INFO/*/speed"},
		{"other target", Path{"OTHERS", []string{"proc", "uptime"}}, true, "OTHERS /proc/uptime"},

		{"ancestor of allowed", Path{"COUNTERS_DB", []string{"COUNTERS"}}, false, ""},
		{"broader glob", Path{"COUNTERS_DB", []string{"COUNTERS", "Ether*"}}, false, ""},
		{"star broader than glob", Path{"COUNTERS_DB", []string{"COUNTERS", "*"}}, false, ""},
		{"raw oid", Path{"COUNTERS_DB", []string{"COUNTERS", "oid:0x1000000000002"}}, false, ""},
		{"sibling field", Path{"STATE_DB", []string{"FAN_INFO", "fan1", "status"}}, false, ""},
		{"ancestor of field", Path{"STATE_DB", []string{"FAN_INFO", "fan1"}}, false, ""},
		{"wrong target", Path{"CONFIG_DB", []string{"TRANSCEIVER_INFO"}}, false, ""},
		{"target case differs", Path{"state_db", []string{"TRANSCEIVER_INFO"}}, false, ""},
		{"empty target", Path{"", []string{"TRANSCEIVER_INFO"}}, false, ""},
		{"whole target", Path{"STATE_DB", nil}, false, ""},
		{"other proc file", Path{"OTHERS", []string{"proc", "loadavg"}}, false, ""},
		{"empty request elem", Path{"STATE_DB", []string{"TRANSCEIVER_INFO", ""}}, false, ""},
		{"question glob", Path{"STATE_DB", []string{"TRANSCEIVER_INFO", "Ethernet?"}}, false, ""},
		{"bracket glob", Path{"STATE_DB", []string{"TRANSCEIVER_INFO", "Ethernet[0-9]"}}, false, ""},
		{"escaped char", Path{"STATE_DB", []string{"TRANSCEIVER_INFO", `Ethernet\0`}}, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entry, ok := p.Allow(tc.req)
			if ok != tc.allow {
				t.Fatalf("Allow(%+v) = %v, want %v", tc.req, ok, tc.allow)
			}
			if entry != tc.entry {
				t.Errorf("Allow(%+v) entry = %q, want %q", tc.req, entry, tc.entry)
			}
		})
	}
}
