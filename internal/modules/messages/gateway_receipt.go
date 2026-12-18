package messages

import (
	"context"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/gocql/gocql"
)

type gatewayRevisionKey struct{}
type gatewayMutationReceipt struct {
	repository *repo
	revision   gocql.UUID
}

// The service keeps the exact revision written by its own repository mutation.
// Reading a marker back after publishing could mistakenly clear a concurrent edit.
func beginGatewayMutation(ctx context.Context, repository Repository) (context.Context, *gatewayMutationReceipt) {
	r, ok := repository.(*repo)
	if !ok || !r.gatewayRecovery {
		return ctx, nil
	}
	revision := gocql.TimeUUID()
	return context.WithValue(ctx, gatewayRevisionKey{}, revision), &gatewayMutationReceipt{r, revision}
}
func gatewayWriteRevision(ctx context.Context) gocql.UUID {
	if revision, ok := ctx.Value(gatewayRevisionKey{}).(gocql.UUID); ok {
		return revision
	}
	return gocql.TimeUUID()
}
func (r *gatewayMutationReceipt) complete(ctx context.Context, roomID, messageID int64, publishErr error) {
	if r == nil || publishErr != nil {
		return
	}
	if r.repository.previewRecovery {
		if _, _, err := rooms.RepairSpaceMessagePreview(ctx, r.repository.session, roomID); err != nil {
			logger.Err("messages", err, map[string]interface{}{"operation": "room_preview_completion"})
			return
		}
	}
	if _, err := clearGatewayMarker(ctx, r.repository.session, roomID, gatewayMarker{messageID, r.revision}); err != nil {
		// The message is already committed. Do not turn a cleanup failure into an HTTP
		// retry of the mutation; the durable marker remains available to a sweep.
		logger.Err("messages", err, map[string]interface{}{"operation": "gateway_marker_completion"})
	}
}
