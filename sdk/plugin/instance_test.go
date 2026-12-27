// SPDX-License-Identifier: Apache-2.0

package plugin_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/sdk/plugin"
)

// recorder notes which of its methods ran.
type recorder struct {
	mu  sync.Mutex
	ran []string
}

func (r *recorder) note(m string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ran = append(r.ran, m)
}

func (r *recorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ran := r.ran
	r.ran = nil
	return ran
}

func (r *recorder) GetInfo(context.Context, *metadatav1.GetInfoRequest) (*metadatav1.GetInfoResponse, error) {
	r.note("GetInfo")
	return &metadatav1.GetInfoResponse{}, nil
}

func (r *recorder) Search(context.Context, *metadatav1.SearchRequest) (*metadatav1.SearchResponse, error) {
	r.note("Search")
	return &metadatav1.SearchResponse{}, nil
}

func (r *recorder) Get(context.Context, *metadatav1.GetRequest) (*metadatav1.GetResponse, error) {
	r.note("Get")
	return &metadatav1.GetResponse{}, nil
}

func (r *recorder) Sync(context.Context, *metadatav1.SyncRequest, plugin.SendFunc) error {
	r.note("Sync")
	return nil
}

func (r *recorder) GetSettingsSchema(context.Context, *metadatav1.GetSettingsSchemaRequest) (*metadatav1.GetSettingsSchemaResponse, error) {
	r.note("GetSettingsSchema")
	return &metadatav1.GetSettingsSchemaResponse{}, nil
}

func (r *recorder) GetSettings(context.Context, *metadatav1.GetSettingsRequest) (*metadatav1.GetSettingsResponse, error) {
	r.note("GetSettings")
	return &metadatav1.GetSettingsResponse{}, nil
}

func (r *recorder) SetSettings(context.Context, *metadatav1.SetSettingsRequest) (*metadatav1.SetSettingsResponse, error) {
	r.note("SetSettings")
	return &metadatav1.SetSettingsResponse{}, nil
}

func (r *recorder) Health(context.Context, *metadatav1.HealthRequest) (*metadatav1.HealthResponse, error) {
	r.note("Health")
	return &metadatav1.HealthResponse{Status: metadatav1.HealthStatus_HEALTH_STATUS_OK}, nil
}

func (r *recorder) SetNetworkProfile(context.Context, *metadatav1.SetNetworkProfileRequest) (*metadatav1.SetNetworkProfileResponse, error) {
	r.note("SetNetworkProfile")
	return &metadatav1.SetNetworkProfileResponse{}, nil
}

// servers runs p behind each server adapter and returns their addresses.
var servers = map[string]func(t *testing.T, p plugin.Plugin) string{
	// Standalone mode: the Connect handler.
	"standalone": func(t *testing.T, p plugin.Plugin) string {
		srv := httptest.NewUnstartedServer(plugin.NewHandler(p, ""))
		srv.Config.Protocols = new(http.Protocols)
		srv.Config.Protocols.SetUnencryptedHTTP2(true)
		srv.Start()
		t.Cleanup(srv.Close)
		return strings.TrimPrefix(srv.URL, "http://")
	},
	// Managed mode: the gRPC service.
	"managed": func(t *testing.T, p plugin.Plugin) string {
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := grpc.NewServer()
		if err := (&plugin.GRPCPlugin{Impl: p}).GRPCServer(nil, srv); err != nil {
			t.Fatal(err)
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(srv.Stop)
		return ln.Addr().String()
	},
}

// TestEveryMethodChecksTheInstance walks the service's descriptor, so a
// method added later can't miss the check.
func TestEveryMethodChecksTheInstance(t *testing.T) {
	desc := metadatav1.MetadataPluginService_ServiceDesc
	var methods []string
	for _, m := range desc.Methods {
		methods = append(methods, m.MethodName)
	}
	for _, s := range desc.Streams {
		methods = append(methods, s.StreamName)
	}
	for name, serve := range servers {
		t.Run(name, func(t *testing.T) {
			p := &recorder{}
			conn, err := grpc.NewClient(serve(t, p), grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			// Empty messages are on the wire what any request may be.
			call := func(method string, header ...string) error {
				ctx := context.Background()
				for _, h := range header {
					ctx = metadata.AppendToOutgoingContext(ctx, plugin.ExpectInstanceHeader, h)
				}
				full := "/" + desc.ServiceName + "/" + method
				if method != "Sync" {
					return conn.Invoke(ctx, full, &emptypb.Empty{}, &emptypb.Empty{})
				}
				s, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, full)
				if err != nil {
					return err
				}
				if err := s.SendMsg(&emptypb.Empty{}); err != nil {
					return err
				}
				if err := s.CloseSend(); err != nil {
					return err
				}
				if err := s.RecvMsg(&emptypb.Empty{}); !errors.Is(err, io.EOF) {
					return err
				}
				return nil
			}

			// An ID counts once a Health answer has given it.
			assertRefused(t, "Search before Health", call("Search", plugin.InstanceID))
			if err := call("Health"); err != nil {
				t.Fatal(err)
			}
			p.take()

			for _, m := range methods {
				unchecked := m == "Health" || m == "GetInfo"
				err := call(m, "nobody")
				ran := p.take()
				if unchecked {
					if err != nil || !slices.Equal(ran, []string{m}) {
						t.Errorf("%s naming an unknown instance: %v, ran %v", m, err, ran)
					}
				} else {
					assertRefused(t, m, err)
					if len(ran) != 0 {
						t.Errorf("%s: plugin code ran: %v", m, ran)
					}
				}
				if err := call(m); err != nil || !slices.Equal(p.take(), []string{m}) {
					t.Errorf("%s without the header: %v", m, err)
				}
				if err := call(m, plugin.InstanceID); err != nil || !slices.Equal(p.take(), []string{m}) {
					t.Errorf("%s naming the instance from Health: %v", m, err)
				}
				if err := call(m, plugin.InstanceID, plugin.InstanceID); err != nil || !slices.Equal(p.take(), []string{m}) {
					t.Errorf("%s naming the instance from Health twice: %v", m, err)
				}
				if unchecked {
					continue
				}
				for _, sent := range [][]string{{""}, {plugin.InstanceID, "nobody"}, {"nobody", plugin.InstanceID}} {
					assertRefused(t, m, call(m, sent...))
					if ran := p.take(); len(ran) != 0 {
						t.Errorf("%s with %q: plugin code ran: %v", m, sent, ran)
					}
				}
			}
		})
	}
}

func assertRefused(t *testing.T, method string, err error) {
	t.Helper()
	st := status.Convert(err)
	if st.Code() != codes.FailedPrecondition {
		t.Errorf("%s: want failed_precondition, got %v", method, err)
		return
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetReason() == plugin.ReasonInstanceChanged {
			return
		}
	}
	t.Errorf("%s: no %s reason in %v", method, plugin.ReasonInstanceChanged, st.Details())
}
