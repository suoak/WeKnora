package stream

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

var errInvalidSteerSnapshot = errors.New("steer snapshot contains an invalid record")

func strictSteerRecord(raw []byte) (interfaces.StreamEvent, error) {
	var evt interfaces.StreamEvent
	if err := json.Unmarshal(raw, &evt); err != nil {
		return evt, errInvalidSteerSnapshot
	}
	if evt.ID == "" || evt.Type != types.ResponseTypeSteer || evt.Data == nil {
		return evt, errInvalidSteerSnapshot
	}
	return evt, nil
}

// ReadSteerEventsStrict takes a detached, non-consuming snapshot. Unlike the
// compatibility reader, corruption is an error and no live-run TTL is touched.
func (r *RedisStreamManager) ReadSteerEventsStrict(ctx context.Context,
	sessionID, messageID string,
) ([]interfaces.StreamEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := r.client.LRange(ctx, r.buildSteerKey(sessionID, messageID), 0, -1).Result()
	if err != nil {
		return nil, err
	}
	events := make([]interfaces.StreamEvent, 0, len(raw))
	for _, record := range raw {
		evt, err := strictSteerRecord([]byte(record))
		if err != nil {
			return nil, err
		}
		evt.SteerSnapshotRaw = record
		events = append(events, evt)
	}
	return events, ctx.Err()
}

// ReadSteerEventsStrict takes the same detached snapshot as the Redis backend,
// under the existing queue lock, without creating or updating a stream.
func (m *MemoryStreamManager) ReadSteerEventsStrict(ctx context.Context,
	sessionID, messageID string,
) ([]interfaces.StreamEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream := m.getStream(sessionID, messageID)
	if stream == nil {
		return nil, nil
	}
	stream.mu.RLock()
	defer stream.mu.RUnlock()
	events := make([]interfaces.StreamEvent, 0, len(stream.steerEvents))
	for _, record := range stream.steerEvents {
		raw, err := json.Marshal(record)
		if err != nil {
			return nil, errInvalidSteerSnapshot
		}
		evt, err := strictSteerRecord(raw)
		if err != nil {
			return nil, err
		}
		evt.SteerSnapshotRaw = string(raw)
		events = append(events, evt)
	}
	return events, ctx.Err()
}
