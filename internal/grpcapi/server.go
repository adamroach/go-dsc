// Package grpcapi serves dscd's gRPC API (dsc.v1.PanelService, defined in
// api/dsc/v1/panel.proto), with the standard health service and server
// reflection.
package grpcapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"time"

	dscv1 "github.com/adamroach/go-dsc/api/dsc/v1"
	"github.com/adamroach/go-dsc/internal/view"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
)

// Options configures a Server.
type Options struct {
	View *view.Service
	Log  *zap.Logger
	// Token, if set, is required as "authorization: Bearer <token>".
	Token string
	// Listen is the address Run serves on.
	Listen string
	// CertFile and KeyFile turn on TLS.
	CertFile, KeyFile string
}

// Server is the gRPC API.
type Server struct {
	opts   Options
	view   *view.Service
	log    *zap.Logger
	token  atomic.Pointer[string]
	health *health.Server
}

const (
	serviceName = "dsc.v1.PanelService"
	streamPing  = 30 * time.Second
	stopTimeout = 5 * time.Second
)

// New returns a server.
func New(opts Options) *Server {
	if opts.Log == nil {
		opts.Log = zap.NewNop()
	}
	s := &Server{opts: opts, view: opts.View, log: opts.Log, health: health.NewServer()}
	s.SetToken(opts.Token)
	return s
}

// SetToken changes the token, e.g. after a config reload.
func (s *Server) SetToken(t string) { s.token.Store(&t) }

// Run serves on Options.Listen until ctx is done.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.opts.Listen)
	if err != nil {
		return fmt.Errorf("grpc: %w", err)
	}
	return s.Serve(ctx, ln)
}

// Serve serves on ln until ctx is done.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	opts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(s.unaryAuth),
		grpc.ChainStreamInterceptor(s.streamAuth),
		// Notice dead clients on long-lived streams; let clients ping.
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: time.Minute, Timeout: 20 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	}
	if s.opts.CertFile != "" {
		creds, err := credentials.NewServerTLSFromFile(s.opts.CertFile, s.opts.KeyFile)
		if err != nil {
			return fmt.Errorf("grpc: %w", err)
		}
		opts = append(opts, grpc.Creds(creds))
	}
	srv := grpc.NewServer(opts...)
	dscv1.RegisterPanelServiceServer(srv, &service{s: s, stop: ctx})
	healthpb.RegisterHealthServer(srv, s.health)
	reflection.Register(srv)

	s.log.Info("serving", zap.String("address", ln.Addr().String()),
		zap.Bool("tls", s.opts.CertFile != ""), zap.Bool("auth", *s.token.Load() != ""))
	go s.trackHealth(ctx)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return fmt.Errorf("grpc: %w", err)
	case <-ctx.Done():
	}
	// Watch streams end with ctx, so a graceful stop only waits for calls
	// in flight.
	stopped := make(chan struct{})
	go func() { srv.GracefulStop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(stopTimeout):
		srv.Stop()
	}
	if err := <-errc; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return fmt.Errorf("grpc: %w", err)
	}
	return nil
}

// trackHealth reports the panel service as serving while the IT-100 is
// connected, following link changes as they happen. The server as a
// whole ("") is always serving.
func (s *Server) trackHealth(ctx context.Context) {
	set := func(up bool) {
		st := healthpb.HealthCheckResponse_NOT_SERVING
		if up {
			st = healthpb.HealthCheckResponse_SERVING
		}
		s.health.SetServingStatus(serviceName, st)
	}
	s.view.Watch(ctx, "grpc health", 0, func(u view.Update) error {
		switch v := u.Value.(type) {
		case view.State:
			set(v.Link.Connected)
		case view.Link:
			set(v.Connected)
		}
		return nil
	})
	s.health.Shutdown()
}

// Authentication: the panel service needs the token; health and
// reflection don't.

func (s *Server) authorize(ctx context.Context, method string) error {
	token := *s.token.Load()
	if token == "" || !strings.HasPrefix(method, "/"+serviceName+"/") {
		return nil
	}
	md, _ := metadata.FromIncomingContext(ctx)
	for _, v := range md.Get("authorization") {
		if t, ok := strings.CutPrefix(v, "Bearer "); ok && subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 {
			return nil
		}
	}
	s.log.Warn("unauthenticated call", zap.String("method", method), zap.String("remote", remote(ctx)))
	return status.Error(codes.Unauthenticated, "a valid token is required")
}

func (s *Server) unaryAuth(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	if err := s.authorize(ctx, info.FullMethod); err != nil {
		return nil, err
	}
	return h(ctx, req)
}

func (s *Server) streamAuth(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	if err := s.authorize(ss.Context(), info.FullMethod); err != nil {
		return err
	}
	return h(srv, ss)
}

func remote(ctx context.Context) string {
	if p, ok := peer.FromContext(ctx); ok {
		return p.Addr.String()
	}
	return ""
}

// toStatus maps a view error to a gRPC status.
func toStatus(err error) error {
	if err == nil {
		return nil
	}
	code := codes.Internal
	switch view.KindOf(err) {
	case view.Invalid:
		code = codes.InvalidArgument
	case view.NotFound:
		code = codes.NotFound
	case view.Unavailable:
		code = codes.Unavailable
	case view.Timeout:
		code = codes.DeadlineExceeded
	case view.Rejected:
		code = codes.Aborted
	default:
		if errors.Is(err, context.Canceled) {
			code = codes.Canceled
		}
	}
	return status.Error(code, err.Error())
}

// service implements dscv1.PanelServiceServer for one Serve call.
type service struct {
	dscv1.UnimplementedPanelServiceServer
	s    *Server
	stop context.Context // done when the server stops
}

func caller(ctx context.Context) context.Context { return view.WithCaller(ctx, remote(ctx)) }

func (v *service) GetState(context.Context, *dscv1.GetStateRequest) (*dscv1.GetStateResponse, error) {
	return &dscv1.GetStateResponse{State: toState(v.s.view.State())}, nil
}

func (v *service) ListActivity(context.Context, *dscv1.ListActivityRequest) (*dscv1.ListActivityResponse, error) {
	out := &dscv1.ListActivityResponse{}
	for _, a := range v.s.view.Activity() {
		out.Activities = append(out.Activities, toActivity(a))
	}
	return out, nil
}

func (v *service) WatchEvents(_ *dscv1.WatchEventsRequest, stream grpc.ServerStreamingServer[dscv1.WatchEventsResponse]) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	defer context.AfterFunc(v.stop, cancel)()
	// Heartbeats let Watch notice a stream that can no longer send; they
	// aren't sent to the client (gRPC keepalive covers the connection).
	err := v.s.view.Watch(ctx, "grpc "+remote(ctx), streamPing, func(u view.Update) error {
		if e := toEvent(u.Value); e != nil {
			return stream.Send(e)
		}
		return nil
	})
	if err != nil && stream.Context().Err() == nil {
		return toStatus(err)
	}
	return nil
}

var armModes = map[dscv1.ArmMode]string{
	dscv1.ArmMode_ARM_MODE_UNSPECIFIED: view.ArmAway,
	dscv1.ArmMode_ARM_MODE_AWAY:        view.ArmAway,
	dscv1.ArmMode_ARM_MODE_STAY:        view.ArmStay,
	dscv1.ArmMode_ARM_MODE_NIGHT:       view.ArmNight,
}

func (v *service) Arm(ctx context.Context, r *dscv1.ArmRequest) (*dscv1.ArmResponse, error) {
	mode, ok := armModes[r.GetMode()]
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "unknown arm mode %v", r.GetMode())
	}
	return &dscv1.ArmResponse{}, toStatus(v.s.view.Arm(caller(ctx), int(r.GetPartition()), mode, r.GetCode()))
}

func (v *service) Disarm(ctx context.Context, r *dscv1.DisarmRequest) (*dscv1.DisarmResponse, error) {
	return &dscv1.DisarmResponse{}, toStatus(v.s.view.Disarm(caller(ctx), int(r.GetPartition()), r.GetCode()))
}

func (v *service) PressKeys(ctx context.Context, r *dscv1.PressKeysRequest) (*dscv1.PressKeysResponse, error) {
	return &dscv1.PressKeysResponse{}, toStatus(v.s.view.PressKeys(caller(ctx), r.GetKeys(), r.GetHold()))
}

var panicTypes = map[dscv1.PanicType]string{
	dscv1.PanicType_PANIC_TYPE_FIRE:      "fire",
	dscv1.PanicType_PANIC_TYPE_AMBULANCE: "ambulance",
	dscv1.PanicType_PANIC_TYPE_POLICE:    "police",
}

func (v *service) Panic(ctx context.Context, r *dscv1.PanicRequest) (*dscv1.PanicResponse, error) {
	kind, ok := panicTypes[r.GetType()]
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "type must be fire, ambulance or police")
	}
	return &dscv1.PanicResponse{}, toStatus(v.s.view.Panic(caller(ctx), kind))
}

func (v *service) TriggerOutput(ctx context.Context, r *dscv1.TriggerOutputRequest) (*dscv1.TriggerOutputResponse, error) {
	return &dscv1.TriggerOutputResponse{}, toStatus(v.s.view.TriggerOutput(caller(ctx), int(r.GetPartition()), int(r.GetOutput())))
}
