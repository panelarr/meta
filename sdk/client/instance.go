// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/gen/panelarr/metadata/v1/metadatav1connect"
	"github.com/panelarr/meta/sdk/plugin"
)

type expectKey struct{}

// ExpectInstance returns a context whose calls name id, the instance_id of a
// Health answer, as the plugin instance they are meant for. A plugin whose
// current ID is another, such as one restarted since, refuses them before doing
// anything (see [plugin.IsInstanceChanged]). Health and GetInfo never name
// one, and an empty id names none.
//
// All clients of this package honour it.
func ExpectInstance(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, expectKey{}, id)
}

func expected(ctx context.Context) string {
	id, _ := ctx.Value(expectKey{}).(string)
	return id
}

// expectConnect puts the expected instance on a remote client's calls.
type expectConnect struct{}

func expectHeader(ctx context.Context, procedure string) string {
	switch procedure {
	case metadatav1connect.MetadataPluginServiceHealthProcedure, metadatav1connect.MetadataPluginServiceGetInfoProcedure:
		return ""
	}
	return expected(ctx)
}

func (expectConnect) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if id := expectHeader(ctx, req.Spec().Procedure); id != "" {
			req.Header().Set(plugin.ExpectInstanceHeader, id)
		}
		return next(ctx, req)
	}
}

func (expectConnect) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		if id := expectHeader(ctx, spec.Procedure); id != "" {
			conn.RequestHeader().Set(plugin.ExpectInstanceHeader, id)
		}
		return conn
	}
}

func (expectConnect) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

// expectMetadata is expectConnect for a managed plugin's gRPC connection.
func expectMetadata(ctx context.Context, method string) context.Context {
	switch method {
	case metadatav1.MetadataPluginService_Health_FullMethodName, metadatav1.MetadataPluginService_GetInfo_FullMethodName:
		return ctx
	}
	if id := expected(ctx); id != "" {
		// Set, not append: a plugin refuses a call with any other value.
		md, _ := metadata.FromOutgoingContext(ctx)
		md = md.Copy()
		md.Set(plugin.ExpectInstanceHeader, id)
		return metadata.NewOutgoingContext(ctx, md)
	}
	return ctx
}

func expectUnary(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	return invoker(expectMetadata(ctx, method), method, req, reply, cc, opts...)
}

func expectStream(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return streamer(expectMetadata(ctx, method), desc, cc, method, opts...)
}
