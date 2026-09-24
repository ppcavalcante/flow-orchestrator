package workflow

// Undo records (Enhancement 1 as a CONVENTION, requested by codex-dojo, 2026-09-24): a forward action records the
// undo for its own effect at the moment it applies it, under a node-scoped key, and that node's compensation
// reads exactly that record — instead of reconstructing the undo later from other state. The record rides the
// same node-completion checkpoint as the forward action's other data, so it is durable exactly when the node's
// completion is. The bytes are OPAQUE to the engine (the action owns their meaning) and are stored base64-encoded
// so they survive every store byte-for-byte. This is a convention, not enforcement: nothing stops other code from
// reading or writing the key; use a distinct node name per effect.

import (
	"encoding/base64"
	"fmt"
)

// undoKeyPrefix namespaces undo records. It is deliberately NOT the engine-reserved "__" prefix, so a consumer
// action (which runs against a sealed data view) may write it.
const undoKeyPrefix = "undo:"

// UndoKey returns the data key under which node nodeName's undo record is stored.
func UndoKey(nodeName string) string { return undoKeyPrefix + nodeName }

// RecordUndo stores undo as node nodeName's undo record. Call it from that node's forward action when the effect
// is applied; a later call for the same node replaces the record.
func RecordUndo(data *WorkflowData, nodeName string, undo []byte) {
	data.Set(UndoKey(nodeName), base64.StdEncoding.EncodeToString(undo))
}

// UndoRecord returns node nodeName's undo record: ok=false when none was recorded; an error when the stored value
// is not a valid undo record (e.g. something else wrote the key).
func UndoRecord(data *WorkflowData, nodeName string) (undo []byte, ok bool, err error) {
	v, found := data.Get(UndoKey(nodeName))
	if !found {
		return nil, false, nil
	}
	s, isStr := v.(string)
	if !isStr {
		return nil, false, fmt.Errorf("%w: undo record for node %q is %T, not an encoded record", ErrValidation, nodeName, v)
	}
	b, derr := base64.StdEncoding.DecodeString(s)
	if derr != nil {
		return nil, false, fmt.Errorf("%w: undo record for node %q is not valid: %w", ErrValidation, nodeName, derr)
	}
	return b, true, nil
}
