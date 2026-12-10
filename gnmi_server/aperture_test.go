package gnmi

// Tests for aperture mode (read-only gNMI relay with a compiled-in path
// allowlist): path normalization, the gRPC gate, server option validation,
// and RPC-level enforcement.

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"flag"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	log "github.com/golang/glog"
	"github.com/golang/protobuf/proto"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	gnoi_system_pb "github.com/openconfig/gnoi/system"
	"github.com/sonic-net/sonic-gnmi/pkg/pathallowlist"
	sdcfg "github.com/sonic-net/sonic-gnmi/sonic_db_config"
	testcert "github.com/sonic-net/sonic-gnmi/testdata/tls"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func apPath(origin, target string, elems ...string) *gnmipb.Path {
	p := &gnmipb.Path{Origin: origin, Target: target}
	for _, e := range elems {
		p.Elem = append(p.Elem, &gnmipb.PathElem{Name: e})
	}
	return p
}

// apKey sets key k=v on element i of p and returns p.
func apKey(p *gnmipb.Path, i int, k, v string) *gnmipb.Path {
	if p.Elem[i].Key == nil {
		p.Elem[i].Key = map[string]string{}
	}
	p.Elem[i].Key[k] = v
	return p
}

// apOC returns an origin "openconfig" path whose list element at index 1
// (e.g. interface, component) is keyed by name.
func apOC(name string, elems ...string) *gnmipb.Path {
	return apKey(apPath("openconfig", "", elems...), 1, "name", name)
}

func apGate(t *testing.T) *apertureGate {
	t.Helper()
	policy, err := ApertureThirdPartyAllowlist()
	if err != nil {
		t.Fatalf("ApertureThirdPartyAllowlist() error = %v", err)
	}
	return &apertureGate{policy: policy}
}

func TestApertureThirdPartyAllowlistDeniesSensitiveTargets(t *testing.T) {
	policy, err := ApertureThirdPartyAllowlist()
	if err != nil {
		t.Fatalf("ApertureThirdPartyAllowlist() error = %v", err)
	}
	for _, target := range []string{"CONFIG_DB", "ASIC_DB", "FLEX_COUNTER_DB", "LOGLEVEL_DB", "SHOW", "EVENTS", "OPERATIONAL"} {
		for _, elem := range []string{"*", "PORT", "COUNTERS"} {
			if entry, ok := policy.Allow(pathallowlist.Path{Target: target, Elems: []string{elem}}); ok {
				t.Errorf("%s /%s allowed by %q", target, elem, entry)
			}
		}
	}
}

// TestApertureThirdPartyAllowlistEntries exercises every allowlist entry with a
// representative request. The table must list every entry exactly once, so an
// entry cannot be added without a test.
func TestApertureThirdPartyAllowlistEntries(t *testing.T) {
	gate := apGate(t)
	db := func(target string) *gnmipb.Path { return apPath("", target) }
	native := func(elems ...string) *gnmipb.Path { return apPath("", "", elems...) }
	tests := []struct {
		entry  string
		prefix *gnmipb.Path
		path   *gnmipb.Path
	}{
		{"COUNTERS_DB /COUNTERS/Ethernet*", db("COUNTERS_DB"), native("COUNTERS", "Ethernet0", "SAI_PORT_STAT_IF_IN_OCTETS")},
		{"COUNTERS_DB /PERIODIC_WATERMARKS", db("COUNTERS_DB"), native("PERIODIC_WATERMARKS", "oid:0x15000000000230")},
		{"COUNTERS_DB /COUNTERS_PORT_NAME_MAP", db("COUNTERS_DB"), native("COUNTERS_PORT_NAME_MAP", "Ethernet0")},
		{"COUNTERS_DB /COUNTERS_QUEUE_NAME_MAP", db("COUNTERS_DB"), native("COUNTERS_QUEUE_NAME_MAP", "Ethernet0:3")},
		{"STATE_DB /PORT_TABLE", db("STATE_DB"), native("PORT_TABLE", "Ethernet0", "speed")},
		{"STATE_DB /TRANSCEIVER_INFO", db("STATE_DB"), native("TRANSCEIVER_INFO", "Ethernet0", "type")},
		{"STATE_DB /TRANSCEIVER_DOM_SENSOR", db("STATE_DB"), native("TRANSCEIVER_DOM_SENSOR", "Ethernet0", "rx1power")},
		{"STATE_DB /TRANSCEIVER_STATUS", db("STATE_DB"), native("TRANSCEIVER_STATUS", "Ethernet0")},
		{"STATE_DB /TEMPERATURE_INFO", db("STATE_DB"), native("TEMPERATURE_INFO", "ASIC")},
		{"STATE_DB /FAN_INFO", db("STATE_DB"), native("FAN_INFO", "FAN-1", "speed")},
		{"STATE_DB /PSU_INFO", db("STATE_DB"), native("PSU_INFO", "PSU 1", "power")},
		{"STATE_DB /NEIGH_STATE_TABLE", db("STATE_DB"), native("NEIGH_STATE_TABLE", "10.0.0.1", "state")},
		{"APPL_DB /LLDP_ENTRY_TABLE", db("APPL_DB"), native("LLDP_ENTRY_TABLE", "Ethernet0", "lldp_rem_sys_name")},
		{"APPL_DB /PORT_TABLE", db("APPL_DB"), native("PORT_TABLE", "Ethernet0", "oper_status")},
		{"OTHERS /platform/cpu", db("OTHERS"), native("platform", "cpu")},
		{"OTHERS /proc/meminfo", db("OTHERS"), native("proc", "meminfo")},
		{"OTHERS /proc/uptime", db("OTHERS"), native("proc", "uptime")},
		{"OTHERS /osversion/build", db("OTHERS"), native("osversion", "build")},
		{"openconfig /interfaces/interface/state", nil, apOC("Ethernet0", "interfaces", "interface", "state", "counters", "in-octets")},
		{"openconfig /interfaces/interface/ethernet/state", nil, apOC("Ethernet0", "interfaces", "interface", "ethernet", "state", "port-speed")},
		{"openconfig /components/component/state", nil, apOC("Ethernet0", "components", "component", "state", "type")},
		{"openconfig /components/component/transceiver/state", nil, apOC("Ethernet0", "components", "component", "transceiver", "state", "form-factor")},
		{"openconfig /components/component/transceiver/physical-channels/channel/state", nil,
			apKey(apOC("Ethernet0", "components", "component", "transceiver", "physical-channels", "channel", "state", "input-power"), 4, "index", "0")},
		{"openconfig /components/component/fan/state", nil, apOC("FAN-1", "components", "component", "fan", "state", "speed")},
		{"openconfig /components/component/power-supply/state", nil, apOC("PSU 1", "components", "component", "power-supply", "state", "output-power")},
		{"openconfig /lldp/interfaces/interface/neighbors", nil, apKey(apPath("openconfig", "", "lldp", "interfaces", "interface", "neighbors"), 2, "name", "Ethernet0")},
	}

	if got := gate.policy.Len(); got != len(tests) {
		t.Errorf("allowlist has %d entries, test table has %d", got, len(tests))
	}
	seen := map[string]bool{}
	for _, tt := range tests {
		t.Run(tt.entry, func(t *testing.T) {
			if seen[tt.entry] {
				t.Fatalf("duplicate test entry")
			}
			seen[tt.entry] = true

			paths := []*gnmipb.Path{tt.path}
			if err := gate.checkPaths(tt.prefix, paths); err != nil {
				t.Fatalf("checkPaths() error = %v, want allowed", err)
			}
			origin, err := apertureOrigin(tt.prefix, paths)
			if err != nil {
				t.Fatalf("apertureOrigin() error = %v", err)
			}
			req, err := normalizeAperturePath(origin, tt.prefix, tt.path)
			if err != nil {
				t.Fatalf("normalizeAperturePath() error = %v", err)
			}
			if got, _ := gate.policy.Allow(req); got != tt.entry {
				t.Errorf("request matched %q, want %q", got, tt.entry)
			}

			// The entry's parent (for single-element entries, the target
			// root) must not be allowed.
			entryElems := strings.Split(strings.SplitN(tt.entry, " /", 2)[1], "/")
			parent := pathallowlist.Path{Target: req.Target, Elems: req.Elems[:len(entryElems)-1]}
			if got, ok := gate.policy.Allow(parent); ok {
				t.Errorf("parent %s /%s allowed by %q", parent.Target, strings.Join(parent.Elems, "/"), got)
			}

			// DB entries are also reachable by namespace and by origin
			// sonic-db, and match the same entry.
			if strings.HasSuffix(req.Target, "_DB") {
				if err := gate.checkPaths(apPath("", req.Target+"/asic0"), paths); err != nil {
					t.Errorf("namespaced target: checkPaths() error = %v, want allowed", err)
				}
				sonicDb := apPath("sonic-db", "", append([]string{req.Target, "localhost"}, req.Elems...)...)
				if err := gate.checkPaths(nil, []*gnmipb.Path{sonicDb}); err != nil {
					t.Errorf("origin sonic-db: checkPaths() error = %v, want allowed", err)
				}
			}
		})
	}
}

func TestApertureCheckPaths(t *testing.T) {
	gate := apGate(t)
	keyed := apPath("", "", "COUNTERS", "Ethernet0")
	keyed.Elem[1].Key = map[string]string{"key": "x"}
	withElement := apPath("", "", "COUNTERS", "Ethernet0")
	withElement.Element = []string{"COUNTERS"}
	targeted := apPath("", "COUNTERS_DB", "COUNTERS", "Ethernet0")

	tests := []struct {
		desc   string
		prefix *gnmipb.Path
		paths  []*gnmipb.Path
		allow  bool
	}{
		{"port counters", apPath("", "COUNTERS_DB"), []*gnmipb.Path{apPath("", "", "COUNTERS", "Ethernet0")}, true},
		{"port counters field", apPath("", "COUNTERS_DB"), []*gnmipb.Path{apPath("", "", "COUNTERS", "Ethernet0", "SAI_PORT_STAT_IF_IN_OCTETS")}, true},
		{"port counters glob", apPath("", "COUNTERS_DB"), []*gnmipb.Path{apPath("", "", "COUNTERS", "Ethernet*")}, true},
		{"queue counters", apPath("", "COUNTERS_DB"), []*gnmipb.Path{apPath("", "", "COUNTERS", "Ethernet0", "Queues")}, true},
		{"prefix elems joined", apPath("", "COUNTERS_DB", "COUNTERS"), []*gnmipb.Path{apPath("", "", "Ethernet0")}, true},
		{"db namespace", apPath("", "COUNTERS_DB/asic0"), []*gnmipb.Path{apPath("", "", "COUNTERS", "Ethernet0")}, true},
		{"transceiver", apPath("", "STATE_DB"), []*gnmipb.Path{apPath("", "", "TRANSCEIVER_INFO", "Ethernet0")}, true},
		{"multiple allowed paths", apPath("", "STATE_DB"), []*gnmipb.Path{apPath("", "", "FAN_INFO"), apPath("", "", "PSU_INFO")}, true},
		{"appl lldp", apPath("", "APPL_DB"), []*gnmipb.Path{apPath("", "", "LLDP_ENTRY_TABLE", "Ethernet0")}, true},
		{"others uptime", apPath("", "OTHERS"), []*gnmipb.Path{apPath("", "", "proc", "uptime")}, true},
		{"sonic-db prefix origin", apPath("sonic-db", ""), []*gnmipb.Path{apPath("", "", "STATE_DB", "localhost", "TRANSCEIVER_INFO", "Ethernet0")}, true},
		{"sonic-db path origin", nil, []*gnmipb.Path{apPath("sonic-db", "", "STATE_DB", "asic0", "TRANSCEIVER_INFO")}, true},

		{"oc interface state", nil, []*gnmipb.Path{apOC("Ethernet0", "interfaces", "interface", "state")}, true},
		{"oc interface counters leaf", nil, []*gnmipb.Path{apOC("Ethernet0", "interfaces", "interface", "state", "counters", "in-octets")}, true},
		{"oc prefix origin", apPath("openconfig", "", "interfaces"), []*gnmipb.Path{apKey(apPath("", "", "interface", "state"), 0, "name", "Ethernet0")}, true},
		{"oc wildcard key", nil, []*gnmipb.Path{apOC("*", "interfaces", "interface", "state")}, true},
		{"oc no key", nil, []*gnmipb.Path{apPath("openconfig", "", "interfaces", "interface", "ethernet", "state")}, true},
		{"oc key value with slash", nil, []*gnmipb.Path{apOC("Ethernet1/1", "interfaces", "interface", "state")}, true},
		{"oc module prefixes", nil, []*gnmipb.Path{apOC("Ethernet0", "openconfig-interfaces:interfaces", "interface", "state", "openconfig-platform-port:hardware-port")}, true},
		{"oc component state", nil, []*gnmipb.Path{apOC("Ethernet0", "components", "component", "state")}, true},
		{"oc transceiver channel", nil, []*gnmipb.Path{apKey(apOC("Ethernet0", "components", "component", "transceiver", "physical-channels", "channel", "state"), 4, "index", "0")}, true},
		{"oc lldp neighbors", nil, []*gnmipb.Path{apOC("Ethernet0", "lldp", "interfaces", "interface", "neighbors")}, true},

		{"config db", apPath("", "CONFIG_DB"), []*gnmipb.Path{apPath("", "", "PORT")}, false},
		{"counters ancestor", apPath("", "COUNTERS_DB"), []*gnmipb.Path{apPath("", "", "COUNTERS")}, false},
		{"counters wildcard", apPath("", "COUNTERS_DB"), []*gnmipb.Path{apPath("", "", "COUNTERS", "*")}, false},
		{"counters oid key", apPath("", "COUNTERS_DB"), []*gnmipb.Path{apPath("", "", "COUNTERS", "oid:0x1000000000001")}, false},
		{"other appl table", apPath("", "APPL_DB"), []*gnmipb.Path{apPath("", "", "ROUTE_TABLE")}, false},
		{"others not listed", apPath("", "OTHERS"), []*gnmipb.Path{apPath("", "", "proc", "loadavg")}, false},
		{"show", apPath("", "SHOW"), []*gnmipb.Path{apPath("", "", "interfaces", "counters")}, false},
		{"events", apPath("", "EVENTS"), []*gnmipb.Path{apPath("", "", "sonic-events-bgp")}, false},
		{"operational", apPath("", "OPERATIONAL"), []*gnmipb.Path{apPath("", "", "proc", "uptime")}, false},
		{"openconfig ancestor", apPath("openconfig", ""), []*gnmipb.Path{apPath("", "", "interfaces")}, false},
		{"oc interface config", nil, []*gnmipb.Path{apOC("Ethernet0", "interfaces", "interface", "config")}, false},
		{"oc interface list entry", nil, []*gnmipb.Path{apOC("Ethernet0", "interfaces", "interface")}, false},
		{"oc components ancestor", nil, []*gnmipb.Path{apPath("openconfig", "", "components")}, false},
		{"oc system", nil, []*gnmipb.Path{apPath("openconfig", "", "system", "state")}, false},
		{"oc element wildcard", nil, []*gnmipb.Path{apPath("openconfig", "", "interfaces", "*", "state")}, false},
		{"oc prefix target", apPath("openconfig", "COUNTERS_DB"), []*gnmipb.Path{apOC("Ethernet0", "interfaces", "interface", "state")}, false},
		{"oc partial wildcard key", nil, []*gnmipb.Path{apOC("Ethernet*", "interfaces", "interface", "state")}, false},
		{"oc bracket in key", nil, []*gnmipb.Path{apOC("a]/config[", "interfaces", "interface", "state")}, false},
		{"oc empty key value", nil, []*gnmipb.Path{apOC("", "interfaces", "interface", "state")}, false},
		{"oc bad key name", nil, []*gnmipb.Path{apKey(apPath("openconfig", "", "interfaces", "interface", "state"), 1, "na*me", "Ethernet0")}, false},
		{"oc empty module", nil, []*gnmipb.Path{apOC("Ethernet0", ":interfaces", "interface", "state")}, false},
		{"oc double module", nil, []*gnmipb.Path{apOC("Ethernet0", "a:b:interfaces", "interface", "state")}, false},
		{"reserved target", apPath("", "openconfig"), []*gnmipb.Path{apPath("", "", "interfaces", "interface", "state")}, false},
		{"sonic-db reserved target", apPath("sonic-db", ""), []*gnmipb.Path{apPath("", "", "openconfig", "localhost", "interfaces", "interface", "state")}, false},
		{"sonic-db path keys", apPath("sonic-db", ""), []*gnmipb.Path{apKey(apPath("", "", "STATE_DB", "localhost", "TRANSCEIVER_INFO"), 2, "name", "Ethernet0")}, false},
		{"missing target", nil, []*gnmipb.Path{apPath("", "", "COUNTERS", "Ethernet0")}, false},
		{"sonic-db with prefix target", apPath("sonic-db", "COUNTERS_DB"), []*gnmipb.Path{apPath("", "", "COUNTERS_DB", "localhost", "COUNTERS", "Ethernet0")}, false},
		{"sonic-db config db", apPath("sonic-db", ""), []*gnmipb.Path{apPath("", "", "CONFIG_DB", "localhost", "PORT")}, false},
		{"sonic-db without instance", apPath("sonic-db", ""), []*gnmipb.Path{apPath("", "", "STATE_DB")}, false},
		{"sonic-db wildcard instance", apPath("sonic-db", ""), []*gnmipb.Path{apPath("", "", "STATE_DB", "*", "TRANSCEIVER_INFO")}, false},
		{"empty path with prefix elems", apPath("", "COUNTERS_DB", "COUNTERS", "Ethernet0"), []*gnmipb.Path{apPath("", "")}, false},
		{"target on path", nil, []*gnmipb.Path{targeted}, false},
		{"path keys", apPath("", "COUNTERS_DB"), []*gnmipb.Path{keyed}, false},
		{"deprecated element", apPath("", "COUNTERS_DB"), []*gnmipb.Path{withElement}, false},
		{"mixed path origins", nil, []*gnmipb.Path{apPath("", "", "COUNTERS"), apPath("sonic-db", "", "STATE_DB", "localhost", "FAN_INFO")}, false},
		{"conflicting origins", apPath("sonic-db", ""), []*gnmipb.Path{apPath("openconfig", "", "STATE_DB", "localhost", "FAN_INFO")}, false},
		{"one denied path", apPath("", "STATE_DB"), []*gnmipb.Path{apPath("", "", "FAN_INFO"), apPath("", "", "BGP_STATE_TABLE")}, false},
		{"three part target", apPath("", "COUNTERS_DB/asic0/x"), []*gnmipb.Path{apPath("", "", "COUNTERS", "Ethernet0")}, false},
		{"namespace on non-db target", apPath("", "OTHERS/x"), []*gnmipb.Path{apPath("", "", "proc", "uptime")}, false},
		{"wildcard namespace", apPath("", "COUNTERS_DB/*"), []*gnmipb.Path{apPath("", "", "COUNTERS", "Ethernet0")}, false},
		{"no paths", apPath("", "COUNTERS_DB"), nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			err := gate.checkPaths(tt.prefix, tt.paths)
			if got := err == nil; got != tt.allow {
				t.Errorf("checkPaths() error = %v, want allow %v", err, tt.allow)
			}
		})
	}
}

func apSubscribeList(prefix *gnmipb.Path, paths ...*gnmipb.Path) *gnmipb.SubscribeRequest {
	list := &gnmipb.SubscriptionList{Prefix: prefix}
	for _, p := range paths {
		list.Subscription = append(list.Subscription, &gnmipb.Subscription{Path: p})
	}
	return &gnmipb.SubscribeRequest{Request: &gnmipb.SubscribeRequest_Subscribe{Subscribe: list}}
}

func TestApertureCheckSubscribeRequest(t *testing.T) {
	gate := apGate(t)
	aliased := apSubscribeList(apPath("", "STATE_DB"), apPath("", "", "FAN_INFO"))
	aliased.GetSubscribe().UseAliases = true

	tests := []struct {
		desc  string
		msg   interface{}
		allow bool
	}{
		{"allowed list", apSubscribeList(apPath("", "STATE_DB"), apPath("", "", "FAN_INFO")), true},
		{"poll", &gnmipb.SubscribeRequest{Request: &gnmipb.SubscribeRequest_Poll{Poll: &gnmipb.Poll{}}}, true},
		{"denied list", apSubscribeList(apPath("", "CONFIG_DB"), apPath("", "", "PORT")), false},
		{"use aliases", aliased, false},
		{"empty list", apSubscribeList(apPath("", "STATE_DB")), false},
		{"aliases request", &gnmipb.SubscribeRequest{Request: &gnmipb.SubscribeRequest_Aliases{Aliases: &gnmipb.AliasList{}}}, false},
		{"no request", &gnmipb.SubscribeRequest{}, false},
		{"nil request", (*gnmipb.SubscribeRequest)(nil), false},
		{"wrong type", &gnmipb.GetRequest{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			err := gate.checkSubscribeRequest(tt.msg)
			if got := err == nil; got != tt.allow {
				t.Errorf("checkSubscribeRequest() error = %v, want allow %v", err, tt.allow)
			}
		})
	}
}

func TestApertureGateUnary(t *testing.T) {
	gate := apGate(t)
	allowedGet := &gnmipb.GetRequest{Prefix: apPath("", "OTHERS"), Path: []*gnmipb.Path{apPath("", "", "proc", "uptime")}}
	deniedGet := &gnmipb.GetRequest{Prefix: apPath("", "CONFIG_DB"), Path: []*gnmipb.Path{apPath("", "", "PORT")}}

	tests := []struct {
		method      string
		req         interface{}
		wantCode    codes.Code
		wantHandled bool
	}{
		{apertureMethodCapabilities, &gnmipb.CapabilityRequest{}, codes.OK, true},
		{apertureMethodGet, allowedGet, codes.OK, true},
		{apertureMethodGet, deniedGet, codes.PermissionDenied, false},
		{apertureMethodGet, &gnmipb.SetRequest{}, codes.PermissionDenied, false},
		{"/gnmi.gNMI/Set", &gnmipb.SetRequest{}, codes.Unimplemented, false},
		{"/gnoi.system.System/Reboot", &gnoi_system_pb.RebootRequest{}, codes.Unimplemented, false},
		{"/gnoi.sonic.SonicService/ShowTechsupport", nil, codes.Unimplemented, false},
	}
	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			handled := false
			handler := func(ctx context.Context, req interface{}) (interface{}, error) {
				handled = true
				return nil, nil
			}
			_, err := gate.unary(context.Background(), tt.req, &grpc.UnaryServerInfo{FullMethod: tt.method}, handler)
			if got := status.Code(err); got != tt.wantCode {
				t.Errorf("code = %v, want %v (err %v)", got, tt.wantCode, err)
			}
			if handled != tt.wantHandled {
				t.Errorf("handler called = %v, want %v", handled, tt.wantHandled)
			}
		})
	}
}

type apertureFakeStream struct {
	grpc.ServerStream
	ctx  context.Context
	msgs []*gnmipb.SubscribeRequest
}

func (f *apertureFakeStream) Context() context.Context {
	if f.ctx == nil {
		return context.Background()
	}
	return f.ctx
}

func (f *apertureFakeStream) RecvMsg(m interface{}) error {
	if len(f.msgs) == 0 {
		return io.EOF
	}
	next := f.msgs[0]
	f.msgs = f.msgs[1:]
	proto.Merge(m.(proto.Message), next)
	return nil
}

func TestApertureGateStream(t *testing.T) {
	gate := apGate(t)

	for _, method := range []string{"/gnoi.file.File/Get", "/gnoi.os.OS/Install", "/gnmi.gNMI/Set"} {
		called := false
		err := gate.stream(nil, &apertureFakeStream{}, &grpc.StreamServerInfo{FullMethod: method},
			func(srv interface{}, ss grpc.ServerStream) error { called = true; return nil })
		if status.Code(err) != codes.Unimplemented || called {
			t.Errorf("%s: code = %v, handler called = %v; want Unimplemented, not called", method, status.Code(err), called)
		}
	}

	// Every message on the stream is checked, not just the first one.
	stream := &apertureFakeStream{msgs: []*gnmipb.SubscribeRequest{
		apSubscribeList(apPath("", "STATE_DB"), apPath("", "", "FAN_INFO")),
		{Request: &gnmipb.SubscribeRequest_Poll{Poll: &gnmipb.Poll{}}},
		apSubscribeList(apPath("", "CONFIG_DB"), apPath("", "", "PORT")),
	}}
	var codesSeen []codes.Code
	err := gate.stream(nil, stream, &grpc.StreamServerInfo{FullMethod: apertureMethodSubscribe},
		func(srv interface{}, ss grpc.ServerStream) error {
			for {
				err := ss.RecvMsg(&gnmipb.SubscribeRequest{})
				if err == io.EOF {
					return nil
				}
				codesSeen = append(codesSeen, status.Code(err))
			}
		})
	if err != nil {
		t.Fatalf("stream() error = %v", err)
	}
	want := []codes.Code{codes.OK, codes.OK, codes.PermissionDenied}
	if len(codesSeen) != len(want) {
		t.Fatalf("RecvMsg codes = %v, want %v", codesSeen, want)
	}
	for i := range want {
		if codesSeen[i] != want[i] {
			t.Errorf("RecvMsg codes = %v, want %v", codesSeen, want)
			break
		}
	}
}

func TestApertureServerOptions(t *testing.T) {
	policy, err := ApertureThirdPartyAllowlist()
	if err != nil {
		t.Fatalf("ApertureThirdPartyAllowlist() error = %v", err)
	}
	noop := func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		return handler(ctx, req)
	}

	tests := []struct {
		desc       string
		config     Config
		commonOpts []grpc.ServerOption
		wantErr    bool
	}{
		{"valid", Config{ApertureAllowlist: policy}, nil, false},
		{"valid with chain interceptor", Config{ApertureAllowlist: policy}, []grpc.ServerOption{grpc.ChainUnaryInterceptor(noop)}, false},
		{"no allowlist", Config{}, nil, true},
		{"translib write", Config{ApertureAllowlist: policy, EnableTranslibWrite: true}, nil, true},
		{"native write", Config{ApertureAllowlist: policy, EnableNativeWrite: true}, nil, true},
		{"unix socket", Config{ApertureAllowlist: policy, UnixSocket: "/var/run/gnmi/gnmi.sock"}, nil, true},
		{"duplicate unary interceptor", Config{ApertureAllowlist: policy}, []grpc.ServerOption{grpc.UnaryInterceptor(noop)}, true},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			cfg := tt.config
			opts, err := apertureServerOptions(&cfg, nil, tt.commonOpts)
			if (err != nil) != tt.wantErr {
				t.Fatalf("apertureServerOptions() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && len(opts) != len(tt.commonOpts)+3 {
				t.Errorf("got %d options, want %d", len(opts), len(tt.commonOpts)+3)
			}
		})
	}
}

// apertureSetRequests returns Set requests of every kind (delete, replace,
// update, all three, empty) against allowlisted and other paths.
func apertureSetRequests() map[string]*gnmipb.SetRequest {
	jsonVal := &gnmipb.TypedValue{Value: &gnmipb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(`{"SAI_PORT_STAT_IF_IN_OCTETS": "1"}`)}}
	targets := []struct {
		desc   string
		prefix *gnmipb.Path
		path   *gnmipb.Path
	}{
		{"allowlisted counters", apPath("", "COUNTERS_DB"), apPath("", "", "COUNTERS", "Ethernet68")},
		{"allowlisted host path", apPath("", "OTHERS"), apPath("", "", "proc", "uptime")},
		{"allowlisted openconfig state", nil, apOC("Ethernet0", "interfaces", "interface", "state", "description")},
		{"openconfig config", nil, apOC("Ethernet0", "interfaces", "interface", "config", "enabled")},
		{"config db", apPath("", "CONFIG_DB"), apPath("", "", "PORT", "Ethernet0")},
		{"origin sonic-db", nil, apPath("sonic-db", "", "CONFIG_DB", "localhost", "PORT", "Ethernet0")},
	}
	reqs := map[string]*gnmipb.SetRequest{"empty": {}}
	for _, tt := range targets {
		update := []*gnmipb.Update{{Path: tt.path, Val: jsonVal}}
		reqs["delete "+tt.desc] = &gnmipb.SetRequest{Prefix: tt.prefix, Delete: []*gnmipb.Path{tt.path}}
		reqs["replace "+tt.desc] = &gnmipb.SetRequest{Prefix: tt.prefix, Replace: update}
		reqs["update "+tt.desc] = &gnmipb.SetRequest{Prefix: tt.prefix, Update: update}
		reqs["delete+replace+update "+tt.desc] = &gnmipb.SetRequest{Prefix: tt.prefix, Delete: []*gnmipb.Path{tt.path}, Replace: update, Update: update}
	}
	return reqs
}

// TestApertureSetDenied checks that the gate rejects every Set before the
// gNMI handler runs, and that the server rejects it again if it gets there.
func TestApertureSetDenied(t *testing.T) {
	gate := apGate(t)
	s := &Server{config: &Config{ApertureMode: true}}
	for desc, req := range apertureSetRequests() {
		t.Run(desc, func(t *testing.T) {
			handled := false
			handler := func(ctx context.Context, req interface{}) (interface{}, error) {
				handled = true
				return &gnmipb.SetResponse{}, nil
			}
			_, err := gate.unary(context.Background(), req, &grpc.UnaryServerInfo{FullMethod: "/gnmi.gNMI/Set"}, handler)
			if status.Code(err) != codes.Unimplemented || handled {
				t.Errorf("gate: code = %v, handler called = %v; want Unimplemented, not called", status.Code(err), handled)
			}
			if _, err := s.Set(context.Background(), req); status.Code(err) != codes.Unimplemented {
				t.Errorf("Server.Set() code = %v, want Unimplemented", status.Code(err))
			}
		})
	}
}

// captureApertureLog runs fn with glog at default verbosity (-v=0) writing
// to stderr, and returns the output.
func captureApertureLog(t *testing.T, fn func()) string {
	t.Helper()
	for name, val := range map[string]string{"logtostderr": "true", "v": "0"} {
		f := flag.Lookup(name)
		if f == nil {
			t.Fatalf("glog flag %q is not registered", name)
		}
		old := f.Value.String()
		if err := flag.Set(name, val); err != nil {
			t.Fatalf("flag.Set(%q) error = %v", name, err)
		}
		defer flag.Set(name, old)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	out := make(chan string)
	go func() {
		var buf bytes.Buffer
		io.Copy(&buf, r)
		r.Close()
		out <- buf.String()
	}()
	stderr := os.Stderr
	os.Stderr = w
	func() {
		defer func() { os.Stderr = stderr }()
		fn()
		log.Flush()
	}()
	w.Close()
	return <-out
}

// apertureDenials returns the log lines that record a denial.
func apertureDenials(out string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "aperture: denied") {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestApertureDenialLogging(t *testing.T) {
	gate := apGate(t)
	addr := &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 4242}
	tcpPeer := peer.NewContext(context.Background(), &peer.Peer{Addr: addr})
	mtlsPeer := peer.NewContext(context.Background(), &peer.Peer{
		Addr: addr,
		AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
			VerifiedChains: [][]*x509.Certificate{{{Subject: pkix.Name{CommonName: "telemetry-collector"}}}},
		}},
	})
	unverifiedPeer := peer.NewContext(context.Background(), &peer.Peer{
		Addr: addr,
		AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
			PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "spoofed"}}},
		}},
	})

	handler := func(ctx context.Context, req interface{}) (interface{}, error) { return nil, nil }
	get := func(ctx context.Context, prefix *gnmipb.Path, paths ...*gnmipb.Path) func() {
		return func() {
			gate.unary(ctx, &gnmipb.GetRequest{Prefix: prefix, Path: paths}, &grpc.UnaryServerInfo{FullMethod: apertureMethodGet}, handler)
		}
	}
	unary := func(ctx context.Context, method string, req interface{}) func() {
		return func() { gate.unary(ctx, req, &grpc.UnaryServerInfo{FullMethod: method}, handler) }
	}
	stream := func(ctx context.Context, method string, msgs ...*gnmipb.SubscribeRequest) func() {
		return func() {
			gate.stream(nil, &apertureFakeStream{ctx: ctx, msgs: msgs}, &grpc.StreamServerInfo{FullMethod: method},
				func(srv interface{}, ss grpc.ServerStream) error {
					for ss.RecvMsg(&gnmipb.SubscribeRequest{}) == nil {
					}
					return nil
				})
		}
	}
	configPort := []*gnmipb.Path{apPath("", "CONFIG_DB"), apPath("", "", "PORT")}
	const from = `from 192.0.2.10:4242: `
	longElem := strings.Repeat("A", 4096)

	tests := []struct {
		desc    string
		call    func()
		want    string // substring of the single denial line; "" means no denial is logged
		notWant string
	}{
		{"get allowed", get(tcpPeer, apPath("", "OTHERS"), apPath("", "", "proc", "uptime")), "", ""},
		{"capabilities", unary(tcpPeer, apertureMethodCapabilities, &gnmipb.CapabilityRequest{}), "", ""},
		{"subscribe allowed", stream(tcpPeer, apertureMethodSubscribe, apSubscribeList(apPath("", "STATE_DB"), apPath("", "", "FAN_INFO"))), "", ""},
		{"get path denied", get(tcpPeer, configPort[0], configPort[1]),
			`aperture: denied "/gnmi.gNMI/Get" ` + from + `"CONFIG_DB /PORT is not allowlisted"`, ""},
		{"get openconfig denied", get(tcpPeer, nil, apOC("Ethernet0", "interfaces", "interface", "config")),
			`aperture: denied "/gnmi.gNMI/Get" ` + from + `"openconfig /interfaces/interface/config is not allowlisted"`, ""},
		{"get wrong request type", unary(tcpPeer, apertureMethodGet, &gnmipb.SetRequest{}),
			`aperture: denied "/gnmi.gNMI/Get" ` + from + `"unexpected request type *gnmi.SetRequest"`, ""},
		{"subscribe path denied", stream(tcpPeer, apertureMethodSubscribe, apSubscribeList(configPort[0], configPort[1])),
			`aperture: denied "/gnmi.gNMI/Subscribe" ` + from + `"CONFIG_DB /PORT is not allowlisted"`, ""},
		{"set", unary(tcpPeer, "/gnmi.gNMI/Set", apertureSetRequests()["update allowlisted counters"]),
			`aperture: denied "/gnmi.gNMI/Set" ` + from + `"method is not supported"`, ""},
		{"gnoi unary", unary(tcpPeer, "/gnoi.system.System/Reboot", &gnoi_system_pb.RebootRequest{}),
			`aperture: denied "/gnoi.system.System/Reboot" ` + from + `"method is not supported"`, ""},
		{"gnoi stream", stream(tcpPeer, "/gnoi.file.File/Get"),
			`aperture: denied "/gnoi.file.File/Get" ` + from + `"method is not supported"`, ""},
		{"verified client certificate", get(mtlsPeer, configPort[0], configPort[1]),
			`from 192.0.2.10:4242 cn="telemetry-collector": "CONFIG_DB /PORT is not allowlisted"`, ""},
		{"unverified client certificate", get(unverifiedPeer, configPort[0], configPort[1]),
			`aperture: denied "/gnmi.gNMI/Get" ` + from, "spoofed"},
		{"no peer", get(context.Background(), configPort[0], configPort[1]),
			`aperture: denied "/gnmi.gNMI/Get" from unknown peer: `, ""},
		{"control characters escaped", get(tcpPeer, configPort[0], apPath("", "", "PORT\nE0101 00:00:00.000000 1 forged.go:1] forged")),
			`"CONFIG_DB /PORT\nE0101 00:00:00.000000 1 forged.go:1] forged is not allowlisted"`, ""},
		{"long reason truncated", get(tcpPeer, configPort[0], apPath("", "", longElem)),
			`"CONFIG_DB /` + longElem[:apertureMaxLogText-len("CONFIG_DB /")] + `..."`, longElem[:apertureMaxLogText]},
		{"long method truncated", unary(tcpPeer, "/"+longElem, nil),
			`aperture: denied "/` + longElem[:apertureMaxLogText-1] + `..." `, longElem[:apertureMaxLogText]},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			out := captureApertureLog(t, tt.call)
			denials := apertureDenials(out)
			if tt.want == "" {
				if len(denials) != 0 {
					t.Errorf("logged %q, want no denial", denials)
				}
				return
			}
			if len(denials) != 1 {
				t.Fatalf("logged %d denial lines %q, want 1", len(denials), denials)
			}
			line := denials[0]
			if !strings.HasPrefix(line, "W") {
				t.Errorf("denial %q is not logged at WARNING severity", line)
			}
			if !strings.Contains(line, tt.want) {
				t.Errorf("denial %q does not contain %q", line, tt.want)
			}
			if tt.notWant != "" && strings.Contains(out, tt.notWant) {
				t.Errorf("log %q contains %q", out, tt.notWant)
			}
		})
	}
}

func createApertureServer(t *testing.T, port int64) *Server {
	t.Helper()
	policy, err := ApertureThirdPartyAllowlist()
	if err != nil {
		t.Fatalf("ApertureThirdPartyAllowlist() error = %v", err)
	}
	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not load server key pair: %s", err)
	}
	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(&tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}))}
	cfg := &Config{
		Port:              port,
		Threshold:         100,
		ImgDir:            "/tmp",
		ApertureMode:      true,
		ApertureAllowlist: policy,
	}
	s, err := NewServer(cfg, tlsOpts, nil)
	if err != nil {
		t.Fatalf("Failed to create gNMI server: %v", err)
	}
	return s
}

func TestApertureRPC(t *testing.T) {
	s := createApertureServer(t, 8081)
	go func() {
		if err := s.Serve(); err != nil {
			t.Errorf("gRPC server err: %v", err)
		}
	}()
	defer s.ForceStop()

	ns, _ := sdcfg.GetDbDefaultNamespace()
	prepareDb(t, ns)

	conn, err := grpc.Dial("127.0.0.1:8081",
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{InsecureSkipVerify: true})))
	if err != nil {
		t.Fatalf("Dialing to 127.0.0.1:8081 failed: %v", err)
	}
	defer conn.Close()
	gClient := gnmipb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("Get", func(t *testing.T) {
		tests := []struct {
			desc     string
			target   string
			path     string
			wantCode codes.Code
		}{
			{"allowed port counters", "COUNTERS_DB", `elem: <name: "COUNTERS" > elem: <name: "Ethernet68" >`, codes.OK},
			{"allowed host uptime", "OTHERS", `elem: <name: "proc" > elem: <name: "uptime" >`, codes.OK},
			{"config db denied", "CONFIG_DB", `elem: <name: "PORT" >`, codes.PermissionDenied},
			{"counters ancestor denied", "COUNTERS_DB", `elem: <name: "COUNTERS" >`, codes.PermissionDenied},
			{"show denied", "SHOW", `elem: <name: "version" >`, codes.PermissionDenied},
			{"oc config denied", "", `origin: "openconfig" elem: <name: "interfaces" > elem: <name: "interface" key: <key: "name" value: "Ethernet0" > > elem: <name: "config" >`, codes.PermissionDenied},
			{"oc_yang target denied", "OC_YANG", `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key: <key: "name" value: "Ethernet0" > > elem: <name: "state" >`, codes.PermissionDenied},
		}
		for _, tt := range tests {
			t.Run(tt.desc, func(t *testing.T) {
				runTestGet(t, ctx, gClient, tt.target, tt.path, tt.wantCode, nil, false)
			})
		}
	})

	t.Run("Capabilities", func(t *testing.T) {
		if _, err := gClient.Capabilities(ctx, &gnmipb.CapabilityRequest{}); err != nil {
			t.Errorf("Capabilities() error = %v", err)
		}
	})

	t.Run("Set denied", func(t *testing.T) {
		counters := &gnmipb.GetRequest{
			Prefix:   apPath("", "COUNTERS_DB"),
			Path:     []*gnmipb.Path{apPath("", "", "COUNTERS", "Ethernet68")},
			Encoding: gnmipb.Encoding_JSON_IETF,
		}
		getCounters := func() []byte {
			t.Helper()
			resp, err := gClient.Get(ctx, counters)
			if err != nil {
				t.Fatalf("Get() error = %v", err)
			}
			if n := resp.GetNotification(); len(n) == 1 && len(n[0].GetUpdate()) == 1 {
				if val := n[0].GetUpdate()[0].GetVal().GetJsonIetfVal(); len(val) > 0 {
					return val
				}
			}
			t.Fatalf("Get() response %v, want one JSON update", resp)
			return nil
		}

		before := getCounters()
		for desc, req := range apertureSetRequests() {
			if _, err := gClient.Set(ctx, req); status.Code(err) != codes.Unimplemented {
				t.Errorf("Set(%s) code = %v, want Unimplemented", desc, status.Code(err))
			}
		}
		if after := getCounters(); !bytes.Equal(before, after) {
			t.Errorf("COUNTERS/Ethernet68 changed after denied Sets:\nbefore %s\nafter  %s", before, after)
		}
	})

	t.Run("denials logged", func(t *testing.T) {
		var setErr, gnoiErr error
		out := captureApertureLog(t, func() {
			_, setErr = gClient.Set(ctx, apertureSetRequests()["delete config db"])
			_, gnoiErr = gnoi_system_pb.NewSystemClient(conn).Time(ctx, &gnoi_system_pb.TimeRequest{})
		})
		if status.Code(setErr) != codes.Unimplemented {
			t.Errorf("Set() code = %v, want Unimplemented", status.Code(setErr))
		}
		// gNOI services are not registered; the unknown service handler
		// routes them through the gate so they are logged too.
		if status.Code(gnoiErr) != codes.Unimplemented {
			t.Errorf("System.Time() code = %v, want Unimplemented", status.Code(gnoiErr))
		}
		denials := strings.Join(apertureDenials(out), "\n")
		for _, method := range []string{"/gnmi.gNMI/Set", "/gnoi.system.System/Time"} {
			if want := `aperture: denied "` + method + `" from 127.0.0.1:`; !strings.Contains(denials, want) {
				t.Errorf("denials %q do not contain %q", denials, want)
			}
		}
	})

	t.Run("gNOI unimplemented", func(t *testing.T) {
		_, err := gnoi_system_pb.NewSystemClient(conn).Time(ctx, &gnoi_system_pb.TimeRequest{})
		if status.Code(err) != codes.Unimplemented {
			t.Errorf("System.Time() code = %v, want Unimplemented", status.Code(err))
		}
	})

	t.Run("Subscribe denied", func(t *testing.T) {
		stream, err := gClient.Subscribe(ctx)
		if err != nil {
			t.Fatalf("Subscribe() error = %v", err)
		}
		req := apSubscribeList(apPath("", "CONFIG_DB"), apPath("", "", "PORT"))
		req.GetSubscribe().Mode = gnmipb.SubscriptionList_ONCE
		if err := stream.Send(req); err != nil {
			t.Fatalf("Send() error = %v", err)
		}
		if _, err := stream.Recv(); status.Code(err) != codes.PermissionDenied {
			t.Errorf("Recv() code = %v, want PermissionDenied", status.Code(err))
		}
	})

	t.Run("Subscribe allowed", func(t *testing.T) {
		stream, err := gClient.Subscribe(ctx)
		if err != nil {
			t.Fatalf("Subscribe() error = %v", err)
		}
		req := apSubscribeList(apPath("", "COUNTERS_DB"), apPath("", "", "COUNTERS", "Ethernet68"))
		req.GetSubscribe().Mode = gnmipb.SubscriptionList_ONCE
		if err := stream.Send(req); err != nil {
			t.Fatalf("Send() error = %v", err)
		}
		if _, err := stream.Recv(); err != nil {
			t.Errorf("Recv() error = %v, want a response", err)
		}
	})
}
