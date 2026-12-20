package workflow

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
)

// Bound the token even for very long workflow IDs. The second component
// of the keyset is authenticated by digest and recovered by unique sequence.
type cursorRecord struct {
	Version                                     uint8
	Expiry, Dry                                 bool
	Store                                       string
	Policy, Epoch, Now, Cutoff, Watermark, Last int64
	ID                                          [sha256.Size]byte
	Before, Replay                              int64
	MaxFamilies, MaxRows                        int
}

type cursorIssuer struct {
	key           []byte
	store         string
	policy, epoch int64
}

func (i cursorIssuer) tag(payload []byte) []byte {
	mac := hmac.New(sha256.New, i.key)
	origin := processClock()
	mac.Write(origin.id[:])
	mac.Write(payload)
	return mac.Sum(nil)
}

func (i cursorIssuer) encode(c *pruneCursor) (string, error) {
	k := c.position()
	r := cursorRecord{
		Version: k.version, Expiry: k.expiry, Dry: k.options.DryRun, Store: k.instance,
		Policy: k.policy, Epoch: k.epoch, Now: k.now, Cutoff: k.cutoff, Watermark: k.watermark, Last: k.last,
		ID: sha256.Sum256([]byte(k.id)), Before: k.options.FinishedBefore.UnixNano(), Replay: int64(k.options.ReplayWindow),
		MaxFamilies: k.options.MaxFamilies, MaxRows: k.options.MaxRows,
	}
	if err := checkValueDepth(r, "retention cursor"); err != nil {
		return "", err
	}
	payload, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(append(payload, i.tag(payload)...)), nil
}

func (i cursorIssuer) decode(ctx context.Context, q rowQuerier, token string, o pruneOptions, expiry bool) (*pruneCursor, error) {
	if len(token) > 1024 {
		return nil, ErrPruneCursor
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) <= sha256.Size || base64.RawURLEncoding.EncodedLen(len(raw)) != len(token) {
		return nil, ErrPruneCursor
	}
	at := len(raw) - sha256.Size
	if !hmac.Equal(raw[at:], i.tag(raw[:at])) {
		return nil, ErrPruneCursor
	}
	var r cursorRecord
	if json.Unmarshal(raw[:at], &r) != nil || r.Version != 1 || r.Store != i.store || r.Policy != i.policy || r.Epoch != i.epoch ||
		r.Expiry != expiry || r.Dry != o.DryRun || r.Before != o.FinishedBefore.UnixNano() || r.Replay != int64(o.ReplayWindow) ||
		r.MaxFamilies != o.MaxFamilies || r.MaxRows != o.MaxRows || r.Last < 0 || r.Last > r.Watermark {
		return nil, ErrPruneCursor
	}
	k := pruneKey{version: r.Version, options: o, expiry: expiry, instance: r.Store, policy: r.Policy, epoch: r.Epoch,
		now: r.Now, cutoff: r.Cutoff, watermark: r.Watermark, last: r.Last}
	if r.Last > 0 {
		query := "SELECT root FROM family_terminals WHERE seq=?"
		if expiry {
			query = "SELECT id FROM retention_expiry WHERE seq=?"
		}
		err = q.QueryRowContext(ctx, query, r.Last).Scan(&k.id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// AUTOINCREMENT cannot reuse a vanished sequence. No tie at
			// this sequence can appear between this read and the writer.
			k.id = "-"
		case err != nil:
			return nil, classifyTxErr("retention cursor key", err)
		case sha256.Sum256([]byte(k.id)) != r.ID:
			return nil, ErrPruneCursor
		}
	}
	return k.cursor(), nil
}

func (s *SQLiteStore) retentionPage(ctx context.Context, o PruneOptions, expiry bool) (prunePage, string, error) {
	if !s.retention {
		return prunePage{}, "", ErrRetentionDisabled
	}
	var issuer cursorIssuer
	if err := s.db.QueryRowContext(ctx, `SELECT cursor_key,hex(instance),rev,epoch FROM retention_clock CROSS JOIN retention_policy`).Scan(&issuer.key, &issuer.store, &issuer.policy, &issuer.epoch); err != nil {
		return prunePage{}, "", classifyTxErr("retention cursor issuer", err)
	}
	if len(issuer.key) != 32 {
		return prunePage{}, "", ErrCorruptData
	}
	opts := pruneOptions{FinishedBefore: o.FinishedBefore.UTC(), ReplayWindow: o.ReplayWindow, MaxFamilies: o.MaxFamilies, MaxRows: o.MaxRows, DryRun: o.DryRun}
	var after *pruneCursor
	if o.Cursor != "" {
		var err error
		after, err = issuer.decode(ctx, s.db, o.Cursor, opts, expiry)
		if err != nil {
			return prunePage{}, "", err
		}
	}
	p, err := s.sweep(ctx, opts, after, expiry)
	if errors.Is(err, ErrPruneCursor) || errors.Is(err, ErrRetentionClock) {
		return p, "", err
	}
	if p.Next == nil {
		return p, "", err
	}
	next, encodeErr := issuer.encode(p.Next)
	if encodeErr != nil {
		return p, "", errors.Join(err, encodeErr)
	}
	return p, next, err
}
