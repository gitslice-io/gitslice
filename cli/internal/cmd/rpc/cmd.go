package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	_ "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

// Deps supplies root CLI runtime helpers that are not on clibase.App.
// Every function field is optional and falls back to a standalone default when nil.
type Deps struct {
	// DefaultServerAddr returns the default server gRPC address.
	DefaultServerAddr func() string
	// AuthContext attaches the user's bearer token to ctx for gRPC calls dialed via app.DialServer.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context
}

func (d Deps) defaultServerAddr() string {
	if d.DefaultServerAddr != nil {
		return d.DefaultServerAddr()
	}
	if value := os.Getenv("GS_SERVER_ADDR"); value != "" {
		return value
	}
	if value := os.Getenv("GITSLICE_GRPC_ADDR"); value != "" {
		return value
	}
	if value := os.Getenv("GITSLICE_SERVER_ADDR"); value != "" {
		return value
	}
	return "api.gitslice.io:443"
}

func (d Deps) authContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if d.AuthContext != nil {
		return d.AuthContext(ctx, cfg)
	}
	if token := strings.TrimSpace(cfg.Token); token != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return ctx
}

// MethodOutput is the structured JSON representation of a generated core RPC method.
type MethodOutput struct {
	Service         string `json:"service"`
	Method          string `json:"method"`
	FullMethod      string `json:"full_method"`
	InputType       string `json:"input_type"`
	OutputType      string `json:"output_type"`
	ClientStreaming bool   `json:"client_streaming"`
	ServerStreaming bool   `json:"server_streaming"`
}

// NewCommand builds `gs rpc`, which lists and calls the server's generated RPC methods.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	rpcCmd := &cobra.Command{
		Use:   "rpc",
		Short: "Call generated core RPCs for diagnostics",
		RunE:  clibase.RequireSubcommand("rpc"),
	}
	clibase.MarkSchemaGroup(rpcCmd)
	rpcListCmd := &cobra.Command{
		Use:   "list",
		Short: "List generated core RPC methods",
		Args:  clibase.NoArgs("gs rpc list"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runList(app, *opts)
		},
	}
	rpcCallServer := ""
	rpcCallRequest := "{}"
	rpcCallUnauthenticated := false
	rpcCallCmd := &cobra.Command{
		Use:   "call <service>/<method> [request-json]",
		Short: "Call a generated core RPC with a JSON request; a server-streaming RPC prints one JSON object per line",
		Args:  clibase.RangeArgs(1, 2, "gs rpc call <service>/<method> ['{...}' | --request '{...}']"),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := rpcCallRequest
			if len(args) == 2 {
				if cmd.Flags().Changed("request") {
					return clibase.UserError("invalid_args", "pass the request either as an argument or with --request, not both", "")
				}
				request = args[1]
			}
			return runCall(app, deps, cmd.Context(), *opts, args[0], request, rpcCallServer, rpcCallUnauthenticated)
		},
	}
	rpcCallCmd.Flags().StringVar(&rpcCallRequest, "request", rpcCallRequest, "JSON request body")
	rpcCallCmd.Flags().StringVar(&rpcCallServer, "server", rpcCallServer, "server gRPC address override")
	rpcCallCmd.Flags().BoolVar(&rpcCallUnauthenticated, "unauthenticated", rpcCallUnauthenticated, "call without adding the saved bearer token")
	rpcCmd.AddCommand(rpcListCmd, rpcCallCmd)

	return rpcCmd
}

func runList(app clibase.App, opts clibase.Options) error {
	methods := GeneratedMethods()
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"methods": methods})
	}
	if opts.Quiet {
		return nil
	}
	for _, method := range methods {
		streaming := ""
		if method.ClientStreaming || method.ServerStreaming {
			streaming = " streaming"
		}
		fmt.Fprintf(app.Stdout(), "%s%s\n", strings.TrimPrefix(method.FullMethod, "/"), streaming)
	}
	return nil
}

func runCall(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, selector, rawRequest, serverAddr string, unauthenticated bool) error {
	method, err := FindMethod(selector)
	if err != nil {
		return err
	}
	if method.IsStreamingClient() {
		return clibase.UserError("unsupported_rpc", "client-streaming RPCs are not supported by gs rpc call", "Use a dedicated CLI command for uploads.")
	}
	cfg := workspace.UserConfig{}
	if unauthenticated {
		if serverAddr == "" {
			partial, err := app.ReadPartialUserConfig()
			if err != nil {
				return err
			}
			serverAddr = partial.ServerAddr
		}
		if serverAddr == "" {
			serverAddr = deps.defaultServerAddr()
		}
	} else {
		cfg, err = app.ReadUserConfig()
		if err != nil {
			return err
		}
		if serverAddr == "" {
			serverAddr = cfg.ServerAddr
		}
	}
	conn, err := app.DialServer(ctx, serverAddr)
	if err != nil {
		return err
	}
	defer conn.Close()

	req := dynamicpb.NewMessage(method.Input())
	unmarshaler := protojson.UnmarshalOptions{DiscardUnknown: false}
	if err := unmarshaler.Unmarshal([]byte(rawRequest), req); err != nil {
		return clibase.UserError("invalid_rpc_request", "invalid RPC request JSON: "+err.Error(), "Use gs rpc list to find the method, then pass request JSON with --request.")
	}
	res := dynamicpb.NewMessage(method.Output())
	callCtx := ctx
	if !unauthenticated {
		callCtx = deps.authContext(ctx, cfg)
	}
	fullMethod := "/" + string(method.Parent().FullName()) + "/" + string(method.Name())
	if method.IsStreamingServer() {
		return runServerStream(app, callCtx, conn, fullMethod, method, req)
	}
	if err := conn.Invoke(callCtx, fullMethod, req, res); err != nil {
		return err
	}
	data, err := protojson.MarshalOptions{Indent: "  ", UseProtoNames: true}.Marshal(res)
	if err != nil {
		return err
	}
	if len(opts.JSONFields) > 0 || opts.JQ != "" || opts.Template != "" {
		var obj map[string]any
		if err := json.Unmarshal(data, &obj); err != nil {
			return err
		}
		return app.WriteJSONOutput(opts, obj)
	}
	_, err = fmt.Fprintln(app.Stdout(), string(data))
	return err
}

// GeneratedMethods returns all generated gRPC methods in the gitslice.core.v1 package.
func GeneratedMethods() []MethodOutput {
	methods := []MethodOutput{}
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		if fd.Package() != "gitslice.core.v1" {
			return true
		}
		services := fd.Services()
		for i := 0; i < services.Len(); i++ {
			service := services.Get(i)
			serviceName := string(service.FullName())
			serviceMethods := service.Methods()
			for j := 0; j < serviceMethods.Len(); j++ {
				method := serviceMethods.Get(j)
				methods = append(methods, MethodOutput{
					Service:         serviceName,
					Method:          string(method.Name()),
					FullMethod:      "/" + serviceName + "/" + string(method.Name()),
					InputType:       string(method.Input().FullName()),
					OutputType:      string(method.Output().FullName()),
					ClientStreaming: method.IsStreamingClient(),
					ServerStreaming: method.IsStreamingServer(),
				})
			}
		}
		return true
	})
	sort.Slice(methods, func(i, j int) bool {
		return methods[i].FullMethod < methods[j].FullMethod
	})
	return methods
}

// FindMethod resolves a `<service>/<method>` selector to a protobuf MethodDescriptor.
func FindMethod(selector string) (protoreflect.MethodDescriptor, error) {
	selector = strings.TrimSpace(strings.TrimPrefix(selector, "/"))
	if selector == "" {
		return nil, clibase.UserError("invalid_args", "RPC method is required", "Use gs rpc call <service>/<method>.")
	}
	parts := strings.Split(selector, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, clibase.UserError("invalid_args", "RPC method must be <service>/<method>", "Example: gs rpc call AuthService/GetAuthStatus --request '{}'.")
	}
	serviceName := parts[0]
	if !strings.Contains(serviceName, ".") {
		serviceName = "gitslice.core.v1." + serviceName
	}
	desc, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(serviceName))
	if err != nil {
		return nil, clibase.UserError("unknown_rpc", "unknown RPC service "+parts[0], "Run gs rpc list to show generated core RPC methods.")
	}
	service, ok := desc.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil, clibase.UserError("unknown_rpc", "descriptor is not an RPC service "+parts[0], "Run gs rpc list to show generated core RPC methods.")
	}
	method := service.Methods().ByName(protoreflect.Name(parts[1]))
	if method == nil {
		return nil, clibase.UserError("unknown_rpc", "unknown RPC method "+selector, "Run gs rpc list to show generated core RPC methods.")
	}
	return method, nil
}

// runServerStream calls a server-streaming RPC and prints each message as
// one line of JSON (NDJSON) as it arrives, until the server ends the stream.
func runServerStream(app clibase.App, ctx context.Context, conn *grpc.ClientConn, fullMethod string, method protoreflect.MethodDescriptor, req proto.Message) error {
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, fullMethod)
	if err != nil {
		return err
	}
	if err := stream.SendMsg(req); err != nil {
		return err
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	marshal := protojson.MarshalOptions{UseProtoNames: true}
	for {
		msg := dynamicpb.NewMessage(method.Output())
		if err := stream.RecvMsg(msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		data, err := marshal.Marshal(msg)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintln(app.Stdout(), string(data)); err != nil {
			return err
		}
	}
}
