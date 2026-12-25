package sync

import (
	"context"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/syncproto"
)

// HeldAsker returns a function that asks node which of a volume's files it
// still has on its disk, with one answer per file in request order.
func HeldAsker(node *config.Node) func(context.Context, syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
	client := newNodeClient(node)
	return func(ctx context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
		var resp syncproto.HeldResponse
		err := client.do(ctx, "/v1/sync/held", req, &resp)
		return resp.Answers, err
	}
}
