package corev1connect_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"

	"connectrpc.com/connect"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/proto/core/v1/corev1connect"
)

func ExampleNewSliceServiceClient() {
	client := corev1connect.NewSliceServiceClient(
		http.DefaultClient,
		"https://api.gitslice.io",
	)

	req := connect.NewRequest(&corev1.ResolveSliceRequest{
		Ref: &corev1.SliceRef{
			Account: "gitslice",
			Slice:   "gitslice",
		},
	})
	if token := os.Getenv("GS_TOKEN"); token != "" {
		req.Header().Set("Authorization", "Bearer "+token)
	}

	resp, err := client.ResolveSlice(context.Background(), req)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(resp.Msg.GetId(), resp.Msg.GetDefinition().GetIncludedPaths())
}

func ExampleNewRepositoryServiceClient() {
	client := corev1connect.NewRepositoryServiceClient(
		http.DefaultClient,
		"https://api.gitslice.io",
	)

	req := connect.NewRequest(&corev1.ReadFileRequest{
		Slice: &corev1.SliceRef{
			Account: "gitslice",
			Slice:   "gitslice",
		},
		Path: "/gitslice/go.mod",
	})
	if token := os.Getenv("GS_TOKEN"); token != "" {
		req.Header().Set("Authorization", "Bearer "+token)
	}

	resp, err := client.ReadFile(context.Background(), req)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s", resp.Msg.GetData())
}
