package gnmi

// Tests for aperture mode (read-only gNMI relay with a compiled-in path
// allowlist): path normalization, the gRPC gate, server option validation,
// and RPC-level enforcement.

import (
	"context"
	"crypto/tls"
	"io"
	"testing"
	"time"

	"github.com/golang/protobuf/proto"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	gnoi_system_pb "github.com/openconfig/gnoi/system"
	"github.com/sonic-net/sonic-gnmi/pkg/pathallowlist"
	sdcfg "github.com/sonic-net/sonic-gnmi/sonic_db_config"
	testcert "github.com/sonic-net/sonic-gnmi/testdata/tls"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

func apPath(origin, target string, elems ...string) *gnmipb.Path {
	p := &gnmipb.Path{Origin: origin, Target: target}
	for _, e := range elems {
		p.Elem = append(p.Elem, &gnmipb.PathElem{Name: e})
	}
	return p
}

func apGate(t *testing.T) *apertureGate {
	t.Helper()
	policy, err := ApertureOAIAllowlist()
	if err != nil {
		t.Fatalf("ApertureOAIAllowlist() error = %v", err)
	}
	return &apertureGate{policy: policy}
}

func TestApertureOAIAllowlistDeniesSensitiveTargets(t *testing.T) {
	policy, err := ApertureOAIAllowlist()
	if err != nil {
		t.Fatalf("ApertureOAIAllowlist() error = %v", err)
	}
	for _, target := range []string{"CONFIG_DB", "ASIC_DB", "FLEX_COUNTER_DB", "LOGLEVEL_DB", "SHOW", "EVENTS", "OPERATIONAL"} {
		for _, elem := range []string{"*", "PORT", "COUNTERS"} {
			if entry, ok := policy.Allow(pathallowlist.Path{Target: target, Elems: []string{elem}}); ok {
				t.Errorf("%s /%s allowed by %q", target, elem, entry)
			}
		}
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

		{"config db", apPath("", "CONFIG_DB"), []*gnmipb.Path{apPath("", "", "PORT")}, false},
		{"counters ancestor", apPath("", "COUNTERS_DB"), []*gnmipb.Path{apPath("", "", "COUNTERS")}, false},
		{"counters wildcard", apPath("", "COUNTERS_DB"), []*gnmipb.Path{apPath("", "", "COUNTERS", "*")}, false},
		{"counters oid key", apPath("", "COUNTERS_DB"), []*gnmipb.Path{apPath("", "", "COUNTERS", "oid:0x1000000000001")}, false},
		{"other appl table", apPath("", "APPL_DB"), []*gnmipb.Path{apPath("", "", "ROUTE_TABLE")}, false},
		{"others not listed", apPath("", "OTHERS"), []*gnmipb.Path{apPath("", "", "proc", "loadavg")}, false},
		{"show", apPath("", "SHOW"), []*gnmipb.Path{apPath("", "", "interfaces", "counters")}, false},
		{"events", apPath("", "EVENTS"), []*gnmipb.Path{apPath("", "", "sonic-events-bgp")}, false},
		{"operational", apPath("", "OPERATIONAL"), []*gnmipb.Path{apPath("", "", "proc", "uptime")}, false},
		{"openconfig origin", apPath("openconfig", ""), []*gnmipb.Path{apPath("", "", "interfaces")}, false},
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
	msgs []*gnmipb.SubscribeRequest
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
	policy, err := ApertureOAIAllowlist()
	if err != nil {
		t.Fatalf("ApertureOAIAllowlist() error = %v", err)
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
			if err == nil && len(opts) != len(tt.commonOpts)+2 {
				t.Errorf("got %d options, want %d", len(opts), len(tt.commonOpts)+2)
			}
		})
	}
}

func TestApertureSetUnimplemented(t *testing.T) {
	s := &Server{config: &Config{ApertureMode: true}}
	_, err := s.Set(context.Background(), &gnmipb.SetRequest{})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("Set() code = %v, want Unimplemented", status.Code(err))
	}
}

func createApertureServer(t *testing.T, port int64) *Server {
	t.Helper()
	policy, err := ApertureOAIAllowlist()
	if err != nil {
		t.Fatalf("ApertureOAIAllowlist() error = %v", err)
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

	t.Run("Set unimplemented", func(t *testing.T) {
		_, err := gClient.Set(ctx, &gnmipb.SetRequest{Delete: []*gnmipb.Path{apPath("", "CONFIG_DB", "PORT")}})
		if status.Code(err) != codes.Unimplemented {
			t.Errorf("Set() code = %v, want Unimplemented", status.Code(err))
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
