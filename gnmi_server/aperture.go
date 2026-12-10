package gnmi

// Aperture mode turns the server into a read-only gNMI relay for an external
// tenant (APERTURE SONiC Hardened gNMI Container, V1). Only gNMI Get,
// Subscribe and Capabilities are served; Set and every gNOI/gNSI service are
// rejected; and every Get/Subscribe path must lie within a compiled-in
// default-deny allowlist. A single disallowed path rejects the whole request.
// Every rejected request is logged at default verbosity with the client
// address.
//
// Allowed paths are native SONiC DB/host paths (DbClient, MixedDbClient,
// NonDbClient) and read-only OpenConfig paths (origin "openconfig"), which
// are served by translib.

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	log "github.com/golang/glog"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/sonic-net/sonic-gnmi/pkg/pathallowlist"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

//go:embed aperture_third_party_allowlist.txt
var apertureThirdPartyAllowlist []byte

const (
	apertureMethodCapabilities = "/gnmi.gNMI/Capabilities"
	apertureMethodGet          = "/gnmi.gNMI/Get"
	apertureMethodSubscribe    = "/gnmi.gNMI/Subscribe"

	apertureOriginSonicDb    = "sonic-db"
	apertureOriginOpenconfig = "openconfig"

	// apertureOpenconfigTarget is the allowlist target for origin
	// "openconfig" paths. It is reserved: native requests naming it as their
	// target are denied so they cannot match OpenConfig entries.
	apertureOpenconfigTarget = "openconfig"

	// apertureKeyWildcard is the only wildcard accepted in a path key value.
	apertureKeyWildcard = "*"

	// apertureForbiddenChars are Redis glob metacharacters (other than "*")
	// and path key syntax; see pkg/pathallowlist.
	apertureForbiddenChars = "*?[]\\"

	// apertureMaxLogText bounds each client-controlled string in a denial
	// log line.
	apertureMaxLogText = 256
)

var errApertureDenied = status.Error(codes.PermissionDenied, "request path is not allowed by policy")

// ApertureThirdPartyAllowlist returns the compiled-in V1 path allowlist for
// third-party telemetry collectors.
func ApertureThirdPartyAllowlist() (*pathallowlist.Policy, error) {
	policy, err := pathallowlist.Parse(bytes.NewReader(apertureThirdPartyAllowlist))
	if err != nil {
		return nil, fmt.Errorf("invalid embedded aperture allowlist: %v", err)
	}
	if policy.Len() == 0 {
		return nil, errors.New("embedded aperture allowlist is empty")
	}
	return policy, nil
}

// apertureServerOptions validates an aperture-mode config and returns
// commonOpts with the aperture gate installed as the outermost interceptor.
func apertureServerOptions(config *Config, tlsOpts, commonOpts []grpc.ServerOption) ([]grpc.ServerOption, error) {
	if config.ApertureAllowlist.Len() == 0 {
		return nil, errors.New("aperture mode requires a non-empty path allowlist")
	}
	if config.EnableTranslibWrite || config.EnableNativeWrite {
		return nil, errors.New("aperture mode is read-only: gNMI writes must be disabled")
	}
	if config.UnixSocket != "" {
		return nil, errors.New("aperture mode does not support a unix socket listener")
	}
	gate := &apertureGate{policy: config.ApertureAllowlist}
	// grpc.UnaryInterceptor/StreamInterceptor always run before any
	// Chain*Interceptor, and grpc panics if either is set twice.
	opts := append([]grpc.ServerOption{
		grpc.UnaryInterceptor(gate.unary),
		grpc.StreamInterceptor(gate.stream),
		grpc.UnknownServiceHandler(apertureUnknownService),
	}, commonOpts...)
	probeOpts := append(append([]grpc.ServerOption{}, tlsOpts...), opts...)
	if err := probeServerOptions(probeOpts); err != nil {
		return nil, fmt.Errorf("aperture mode: incompatible server options: %v", err)
	}
	return opts, nil
}

func probeServerOptions(opts []grpc.ServerOption) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	grpc.NewServer(opts...).Stop()
	return nil
}

// apertureUnknownService handles calls to unregistered services (gNOI, gNSI,
// reflection) and methods. Without it grpc rejects them before any
// interceptor runs; with it they reach the stream gate, which denies and
// logs them, so this handler is not normally called.
func apertureUnknownService(srv interface{}, stream grpc.ServerStream) error {
	return status.Error(codes.Unimplemented, "unknown service or method")
}

type apertureGate struct {
	policy *pathallowlist.Policy
}

func (g *apertureGate) unary(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	switch info.FullMethod {
	case apertureMethodCapabilities:
	case apertureMethodGet:
		getReq, ok := req.(*gnmipb.GetRequest)
		if !ok {
			return nil, apertureDeny(ctx, info.FullMethod, fmt.Errorf("unexpected request type %T", req))
		}
		if err := g.checkPaths(getReq.GetPrefix(), getReq.GetPath()); err != nil {
			return nil, apertureDeny(ctx, info.FullMethod, err)
		}
	default:
		return nil, apertureUnsupported(ctx, info.FullMethod)
	}
	return handler(ctx, req)
}

func (g *apertureGate) stream(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if info.FullMethod != apertureMethodSubscribe {
		return apertureUnsupported(ss.Context(), info.FullMethod)
	}
	return handler(srv, &apertureSubscribeStream{ServerStream: ss, gate: g})
}

// apertureSubscribeStream checks every SubscribeRequest as the handler
// receives it, so a later SubscriptionList on the same stream is gated too.
type apertureSubscribeStream struct {
	grpc.ServerStream
	gate *apertureGate
}

func (s *apertureSubscribeStream) RecvMsg(m interface{}) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	if err := s.gate.checkSubscribeRequest(m); err != nil {
		return apertureDeny(s.ServerStream.Context(), apertureMethodSubscribe, err)
	}
	return nil
}

func (g *apertureGate) checkSubscribeRequest(m interface{}) error {
	req, ok := m.(*gnmipb.SubscribeRequest)
	if !ok || req == nil {
		return fmt.Errorf("unexpected request type %T", m)
	}
	switch r := req.GetRequest().(type) {
	case *gnmipb.SubscribeRequest_Subscribe:
		list := r.Subscribe
		if list.GetUseAliases() {
			return errors.New("aliases are not supported")
		}
		subs := list.GetSubscription()
		if len(subs) == 0 {
			return errors.New("empty subscription list")
		}
		paths := make([]*gnmipb.Path, 0, len(subs))
		for _, sub := range subs {
			paths = append(paths, sub.GetPath())
		}
		return g.checkPaths(list.GetPrefix(), paths)
	case *gnmipb.SubscribeRequest_Poll:
		return nil
	default:
		return fmt.Errorf("unsupported subscribe request %T", r)
	}
}

// checkPaths returns nil only if every path, joined with prefix the same way
// the SONiC data clients join them, is covered by the allowlist.
func (g *apertureGate) checkPaths(prefix *gnmipb.Path, paths []*gnmipb.Path) error {
	if len(paths) == 0 {
		return errors.New("no paths")
	}
	origin, err := apertureOrigin(prefix, paths)
	if err != nil {
		return err
	}
	for _, path := range paths {
		req, err := normalizeAperturePath(origin, prefix, path)
		if err != nil {
			return err
		}
		if _, ok := g.policy.Allow(req); !ok {
			return fmt.Errorf("%s /%s is not allowlisted", req.Target, strings.Join(req.Elems, "/"))
		}
	}
	return nil
}

// apertureOrigin resolves the request origin: the prefix origin if set,
// otherwise the origin shared by all paths.
func apertureOrigin(prefix *gnmipb.Path, paths []*gnmipb.Path) (string, error) {
	if origin := prefix.GetOrigin(); origin != "" {
		for _, path := range paths {
			if o := path.GetOrigin(); o != "" && o != origin {
				return "", fmt.Errorf("path origin %q conflicts with prefix origin %q", o, origin)
			}
		}
		return origin, nil
	}
	origin := paths[0].GetOrigin()
	for _, path := range paths[1:] {
		if path.GetOrigin() != origin {
			return "", errors.New("paths have mixed origins")
		}
	}
	return origin, nil
}

// normalizeAperturePath maps a request path onto the allowlist namespace.
// Elems are prefix elems followed by path elems. Supported origins:
//   - "": prefix target "DB" or "DB/namespace" (DbClient) or "OTHERS"
//     (NonDbClient).
//   - "sonic-db": no prefix target; elems are /DB/instance/table/...
//     (MixedDbClient); the instance element is not matched.
//   - "openconfig": no prefix target (Get would otherwise route a DB target
//     to DbClient while Subscribe uses translib); matched against target
//     "openconfig". Path keys are allowed and are not matched, so any
//     instance of an allowlisted subtree is allowed; a key value may be
//     exactly "*". A "module:" element name prefix is not matched (translib
//     validates it).
//
// Path keys are denied for the native origins. Anything ambiguous between
// data clients is denied.
func normalizeAperturePath(origin string, prefix, path *gnmipb.Path) (pathallowlist.Path, error) {
	var none pathallowlist.Path
	if len(prefix.GetElement()) > 0 || len(path.GetElement()) > 0 {
		return none, errors.New("deprecated element field is not supported")
	}
	// DbClient ignores prefix elems when path elems are nil.
	if len(path.GetElem()) == 0 {
		return none, errors.New("path has no elements")
	}
	if path.GetTarget() != "" {
		return none, errors.New("target must be set on the prefix")
	}
	elems := make([]string, 0, len(prefix.GetElem())+len(path.GetElem()))
	openconfig := origin == apertureOriginOpenconfig
	for _, pe := range append(append([]*gnmipb.PathElem{}, prefix.GetElem()...), path.GetElem()...) {
		if len(pe.GetKey()) > 0 {
			if !openconfig {
				return none, errors.New("path keys are only supported with origin openconfig")
			}
			if err := validApertureKeys(pe.GetKey()); err != nil {
				return none, err
			}
		}
		name := pe.GetName()
		if openconfig {
			var err error
			if name, err = stripApertureModule(name); err != nil {
				return none, err
			}
		}
		elems = append(elems, name)
	}

	switch origin {
	case "":
		target, err := apertureTarget(prefix.GetTarget())
		if err != nil {
			return none, err
		}
		if target == apertureOpenconfigTarget {
			return none, fmt.Errorf("target %q is reserved", target)
		}
		return pathallowlist.Path{Target: target, Elems: elems}, nil
	case apertureOriginSonicDb:
		if prefix.GetTarget() != "" {
			return none, errors.New("prefix target is not supported with origin sonic-db")
		}
		if len(elems) < 2 {
			return none, errors.New("sonic-db path must start with /DB/instance")
		}
		if !validApertureName(elems[1]) {
			return none, fmt.Errorf("invalid instance %q", elems[1])
		}
		if elems[0] == apertureOpenconfigTarget {
			return none, fmt.Errorf("target %q is reserved", elems[0])
		}
		return pathallowlist.Path{Target: elems[0], Elems: elems[2:]}, nil
	case apertureOriginOpenconfig:
		if prefix.GetTarget() != "" {
			return none, errors.New("prefix target is not supported with origin openconfig")
		}
		return pathallowlist.Path{Target: apertureOpenconfigTarget, Elems: elems}, nil
	default:
		return none, fmt.Errorf("origin %q is not supported", origin)
	}
}

// apertureTarget validates a prefix target and strips an optional DB
// namespace suffix ("COUNTERS_DB/asic0" -> "COUNTERS_DB").
func apertureTarget(target string) (string, error) {
	if target == "" {
		return "", errors.New("missing target")
	}
	parts := strings.Split(target, "/")
	if len(parts) > 2 {
		return "", fmt.Errorf("invalid target %q", target)
	}
	for _, part := range parts {
		if !validApertureName(part) {
			return "", fmt.Errorf("invalid target %q", target)
		}
	}
	if len(parts) == 2 && !strings.HasSuffix(parts[0], "_DB") {
		return "", fmt.Errorf("namespace is only supported on DB targets: %q", target)
	}
	return parts[0], nil
}

func validApertureName(s string) bool {
	return s != "" && !strings.ContainsAny(s, apertureForbiddenChars)
}

// validApertureKeys checks OpenConfig list keys: names must be literal and
// values literal or exactly "*", so a key cannot be used to escape its
// element when translib renders the path.
func validApertureKeys(keys map[string]string) error {
	for k, v := range keys {
		if !validApertureName(k) {
			return fmt.Errorf("invalid key name %q", k)
		}
		if v != apertureKeyWildcard && !validApertureName(v) {
			return fmt.Errorf("invalid value for key %q", k)
		}
	}
	return nil
}

// stripApertureModule removes an optional YANG module prefix from an
// OpenConfig element name ("openconfig-interfaces:interfaces" ->
// "interfaces").
func stripApertureModule(name string) (string, error) {
	i := strings.Index(name, ":")
	if i < 0 {
		return name, nil
	}
	module, local := name[:i], name[i+1:]
	if module == "" || local == "" || strings.Contains(local, ":") {
		return "", fmt.Errorf("invalid element name %q", name)
	}
	return local, nil
}

func apertureDeny(ctx context.Context, method string, reason error) error {
	logApertureDenial(ctx, method, reason.Error())
	return errApertureDenied
}

func apertureUnsupported(ctx context.Context, method string) error {
	logApertureDenial(ctx, method, "method is not supported")
	return status.Errorf(codes.Unimplemented, "%s is not supported", method)
}

// logApertureDenial logs every rejected request at default verbosity.
// Client-controlled strings are quoted and truncated so a request cannot
// forge log lines or write unbounded output.
func logApertureDenial(ctx context.Context, method, reason string) {
	log.Warningf("aperture: denied %q from %s: %q", apertureLogText(method), aperturePeer(ctx), apertureLogText(reason))
}

// aperturePeer describes the client: its address and, if it presented a
// verified certificate, the certificate common name.
func aperturePeer(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return "unknown peer"
	}
	desc := p.Addr.String()
	if tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo); ok {
		if chains := tlsInfo.State.VerifiedChains; len(chains) > 0 && len(chains[0]) > 0 {
			desc += fmt.Sprintf(" cn=%q", apertureLogText(chains[0][0].Subject.CommonName))
		}
	}
	return desc
}

func apertureLogText(s string) string {
	if len(s) > apertureMaxLogText {
		return s[:apertureMaxLogText] + "..."
	}
	return s
}
