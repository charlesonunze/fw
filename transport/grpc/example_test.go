package fwgrpc_test

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"time"

	"github.com/charlesonunze/fw"
	fwgrpc "github.com/charlesonunze/fw/transport/grpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	// This stands in for the code that protoc generates from your proto files.
	pb "google.golang.org/grpc/interop/grpc_testing"
)

// echoModule implements one gRPC service, which sends back what it gets.
type echoModule struct {
	pb.UnimplementedTestServiceServer
}

func (m echoModule) RegisterGRPC(server *grpc.Server) {
	pb.RegisterTestServiceServer(server, m)
}

func (echoModule) UnaryCall(_ context.Context, request *pb.SimpleRequest) (*pb.SimpleResponse, error) {
	return &pb.SimpleResponse{Payload: request.GetPayload()}, nil
}

func (echoModule) Name() fw.ModuleName                  { return "echo" }
func (echoModule) Imports() []fw.ModuleName             { return nil }
func (echoModule) Register(*fw.Deps) error              { return nil }
func (echoModule) Init(context.Context, *fw.Deps) error { return nil }
func (echoModule) Health(context.Context) error         { return nil }
func (echoModule) Close() error                         { return nil }

func Example() {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	transport := fwgrpc.New(fwgrpc.Config{
		Addr: "127.0.0.1:0", // Any free port. An app picks one, such as ":9090".
	})
	app := fw.New(fw.Config{
		Logger:     slog.New(slog.DiscardHandler),
		Transports: []fw.Transport{transport},
	})
	if err := app.RegisterModules(echoModule{}); err != nil {
		log.Fatal(err)
	}

	go func() {
		defer stop()
		fmt.Println(call(ctx, transport, "Hello, ada!"))
	}()
	if err := app.Start(ctx); err != nil {
		log.Fatal(err)
	}
	// Output: Hello, ada!
}

// call sends message to the application once its port is open.
func call(ctx context.Context, transport *fwgrpc.Transport, message string) string {
	for transport.Addr() == nil {
		time.Sleep(time.Millisecond)
	}
	connection, err := grpc.NewClient(transport.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		log.Fatal(err)
	}
	defer connection.Close()
	response, err := pb.NewTestServiceClient(connection).UnaryCall(ctx, &pb.SimpleRequest{
		Payload: &pb.Payload{Body: []byte(message)},
	})
	if err != nil {
		log.Fatal(err)
	}
	return string(response.GetPayload().GetBody())
}
