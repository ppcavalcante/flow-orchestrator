package workflow

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4a: durable retry surface, validation, identity, refusal, and the attempt ledger's storage.

func goodRetryPolicy() DurableRetryPolicy {
	return DurableRetryPolicy{MaxAttempts: 3, InitialDelay: time.Second, MaxDelay: time.Minute, Factor: 2, Jitter: 0.2,
		PolicyVersion: "v1"}
}

func durableBuilder(p DurableRetryPolicy) *WorkflowBuilder {
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithDurableRetry(p)
	return b
}

func TestDurableRetry_PolicyValidation(t *testing.T) {
	_, err := durableBuilder(goodRetryPolicy()).Build()
	require.NoError(t, err)
	bad := map[string]func(*DurableRetryPolicy){
		"zero attempts":         func(p *DurableRetryPolicy) { p.MaxAttempts = 0 },
		"too many attempts":     func(p *DurableRetryPolicy) { p.MaxAttempts = MaxDurableAttempts + 1 },
		"tiny initial delay":    func(p *DurableRetryPolicy) { p.InitialDelay = time.Microsecond },
		"max below initial":     func(p *DurableRetryPolicy) { p.MaxDelay = p.InitialDelay / 2 },
		"max above the bound":   func(p *DurableRetryPolicy) { p.MaxDelay = MaxDurableRetryDelay + 1 },
		"factor below one":      func(p *DurableRetryPolicy) { p.Factor = 0.5 },
		"factor NaN":            func(p *DurableRetryPolicy) { p.Factor = math.NaN() },
		"factor Inf":            func(p *DurableRetryPolicy) { p.Factor = math.Inf(1) },
		"factor too large":      func(p *DurableRetryPolicy) { p.Factor = MaxDurableRetryFactor + 1 },
		"negative jitter":       func(p *DurableRetryPolicy) { p.Jitter = -0.1 },
		"jitter above one":      func(p *DurableRetryPolicy) { p.Jitter = 1.5 },
		"jitter NaN":            func(p *DurableRetryPolicy) { p.Jitter = math.NaN() },
		"empty version":         func(p *DurableRetryPolicy) { p.PolicyVersion = "" },
		"oversized version":     func(p *DurableRetryPolicy) { p.PolicyVersion = string(make([]byte, 65)) },
		"non-printable version": func(p *DurableRetryPolicy) { p.PolicyVersion = "v\n1" },
	}
	for name, mutate := range bad {
		t.Run(name, func(t *testing.T) {
			p := goodRetryPolicy()
			mutate(&p)
			_, err := durableBuilder(p).Build()
			require.ErrorIs(t, err, ErrValidation)
		})
	}
}

func TestDurableRetry_RequiresReadyMode(t *testing.T) {
	b := NewWorkflowBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithDurableRetry(goodRetryPolicy())
	_, err := b.Build()
	require.ErrorIs(t, err, ErrValidation)

	b = NewWorkflowBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithCompensation(readyNoop()).WithCompensationRetries(1)
	_, err = b.Build()
	require.ErrorIs(t, err, ErrValidation)
}

func TestDurableRetry_RefusesStacking(t *testing.T) {
	retryable := NewRetryableAction(readyNoop(), 2, time.Millisecond)
	selfComposite := NewCompositeAction(readyNoop())
	selfComposite.Add(selfComposite) // a cycle: the walk must terminate
	cases := map[string]func(*WorkflowBuilder){
		"WithRetries": func(b *WorkflowBuilder) {
			b.AddNode("a").WithAction(readyNoop()).WithRetries(2).WithDurableRetry(goodRetryPolicy())
		},
		"RetryableAction": func(b *WorkflowBuilder) {
			b.AddNode("a").WithAction(retryable).WithDurableRetry(goodRetryPolicy())
		},
		"nested RetryableAction": func(b *WorkflowBuilder) {
			inner := NewCompositeAction(readyNoop(), NewCompositeAction(retryable))
			b.AddNode("a").WithAction(inner).WithDurableRetry(goodRetryPolicy())
		},
		"timer": func(b *WorkflowBuilder) { b.AddTimer("t", time.Hour).WithDurableRetry(goodRetryPolicy()) },
		"signal wait": func(b *WorkflowBuilder) {
			b.AddWaitForSignal("w", "go").WithDurableRetry(goodRetryPolicy())
		},
		"signal wait with timeout": func(b *WorkflowBuilder) {
			b.AddWaitForSignalTimeout("w", "go", time.Hour).WithDurableRetry(goodRetryPolicy())
		},
	}
	for name, add := range cases {
		t.Run(name, func(t *testing.T) {
			b := readyBuilder()
			add(b)
			_, err := b.Build()
			require.ErrorIs(t, err, ErrValidation)
		})
	}
	assert.False(t, hasRetryWrapper(selfComposite), "the walk terminates on a cyclic composite")
	assert.True(t, hasRetryWrapper(NewCompositeAction(selfComposite, retryable)))
	b := readyBuilder()
	b.AddNode("a").WithAction(selfComposite).WithDurableRetry(goodRetryPolicy())
	_, err := b.Build()
	require.ErrorIs(t, err, ErrValidation, "a cyclic composite is refused by the executability check, as before")
}

func TestDurableRetry_CompositeIsSnapshotAtBuild(t *testing.T) {
	c := NewCompositeAction(readyNoop())
	b := readyBuilder()
	b.AddNode("a").WithAction(c).WithDurableRetry(goodRetryPolicy())
	d, err := b.Build()
	require.NoError(t, err)
	c.Add(NewRetryableAction(readyNoop(), 2, time.Millisecond))
	built, ok := d.nodes["a"].action.(*CompositeAction)
	require.True(t, ok)
	assert.Len(t, built.actions, 1, "a later Add on the caller's composite does not reach the built node")
	assert.False(t, hasRetryWrapper(built))
}

func TestDurableRetry_CompensationRetries(t *testing.T) {
	build := func(nb func(*NodeBuilder)) error {
		b := readyBuilder()
		nb(b.AddNode("a").WithAction(readyNoop()))
		_, err := b.Build()
		return err
	}
	require.NoError(t, build(func(n *NodeBuilder) { n.WithCompensation(readyNoop()).WithCompensationRetries(3) }))
	require.ErrorIs(t, build(func(n *NodeBuilder) { n.WithCompensationRetries(1) }), ErrValidation, "needs a compensation")
	require.ErrorIs(t, build(func(n *NodeBuilder) { n.WithCompensation(readyNoop()).WithCompensationRetries(-1) }), ErrValidation)
	require.ErrorIs(t, build(func(n *NodeBuilder) {
		n.WithCompensation(readyNoop()).WithCompensationRetries(MaxCompensationRetries + 1)
	}), ErrValidation)
}

func TestDurableRetry_IdentityBindsThePolicy(t *testing.T) {
	digest := func(nb func(*NodeBuilder)) string {
		b := readyBuilder()
		nb(b.AddNode("a").WithAction(readyNoop()))
		d, err := b.Build()
		require.NoError(t, err)
		return d.DefinitionDigest()
	}
	plain := digest(func(*NodeBuilder) {})
	with := func(mut func(*DurableRetryPolicy)) string {
		return digest(func(n *NodeBuilder) {
			p := goodRetryPolicy()
			mut(&p)
			n.WithDurableRetry(p)
		})
	}
	base := with(func(*DurableRetryPolicy) {})
	assert.NotEqual(t, plain, base)
	assert.Equal(t, base, with(func(*DurableRetryPolicy) {}), "the same policy is the same identity")
	variants := map[string]func(*DurableRetryPolicy){
		"version":  func(p *DurableRetryPolicy) { p.PolicyVersion = "v2" },
		"attempts": func(p *DurableRetryPolicy) { p.MaxAttempts = 4 },
		"initial":  func(p *DurableRetryPolicy) { p.InitialDelay = 2 * time.Second },
		"max":      func(p *DurableRetryPolicy) { p.MaxDelay = 2 * time.Minute },
		"factor":   func(p *DurableRetryPolicy) { p.Factor = 3 },
		"jitter":   func(p *DurableRetryPolicy) { p.Jitter = 0.3 },
		"classify": func(p *DurableRetryPolicy) { p.Classify = func(error) RetryDecision { return RetryDecision{} } },
	}
	seen := map[string]string{"plain": plain, "base": base}
	for name, mut := range variants {
		d := with(mut)
		for other, od := range seen {
			assert.NotEqual(t, od, d, "%s must differ from %s", name, other)
		}
		seen[name] = d
	}
	comp := digest(func(n *NodeBuilder) { n.WithCompensation(readyNoop()) })
	compRetries := digest(func(n *NodeBuilder) { n.WithCompensation(readyNoop()).WithCompensationRetries(2) })
	assert.NotEqual(t, comp, compRetries)

	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop())
	d, err := b.Build()
	require.NoError(t, err)
	assert.Empty(t, durableIdentityEntries(d.nodes["a"]), "an unconfigured node adds nothing: its digest bytes are unchanged")
}

// Every drive entry refuses a graph with a durable option before it writes anything.
func TestDurableRetry_DrivesRefusedBeforeAnyEffect(t *testing.T) {
	graphs := map[string]func(*WorkflowBuilder){
		"durable retry": func(b *WorkflowBuilder) {
			b.AddNode("a").WithAction(readyNoop()).WithDurableRetry(goodRetryPolicy())
		},
		"compensation retries": func(b *WorkflowBuilder) {
			b.AddNode("a").WithAction(readyNoop()).WithCompensation(readyNoop()).WithCompensationRetries(1)
		},
	}
	for gname, add := range graphs {
		drives := map[string]func(*Workflow) error{
			"Execute":          func(w *Workflow) error { return w.Execute(context.Background()) },
			"ExecuteResumable": func(w *Workflow) error { return w.ExecuteResumable(context.Background()) },
			"Tick":             func(w *Workflow) error { _, err := w.Tick(context.Background(), time.Now()); return err },
			"DeliverAndResume": func(w *Workflow) error {
				return w.DeliverAndResume(context.Background(), Signal{ID: "s1", Name: "go"})
			},
		}
		for dname, drive := range drives {
			t.Run(gname+"/"+dname, func(t *testing.T) {
				s := readySQLite(t)
				b := readyBuilder()
				add(b)
				w := readyWF(t, b, s)
				require.ErrorIs(t, drive(w), errDurableRetryUnavailable)
				_, err := s.Load(w.WorkflowID)
				require.ErrorIs(t, err, ErrNotFound, "no journal was written")
				var signals int
				require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM signals`).Scan(&signals))
				assert.Zero(t, signals, "nothing was delivered")
			})
		}
	}
}

func TestCurrentAttempt_ScopedToItsContext(t *testing.T) {
	_, _, ok := CurrentAttempt(context.Background())
	assert.False(t, ok)
	ctx := context.WithValue(context.Background(), currentAttemptKey{}, currentAttempt{number: 2, remaining: 1})
	n, r, ok := CurrentAttempt(ctx)
	require.True(t, ok)
	assert.Equal(t, [2]uint32{2, 1}, [2]uint32{n, r})
	_, _, ok = CurrentAttempt(withoutCurrentAttempt(ctx))
	assert.False(t, ok, "a nested drive does not see the enclosing attempt")
}

func TestPublicAttemptCode(t *testing.T) {
	assert.Equal(t, uint16(7), publicAttemptCode(7))
	assert.Equal(t, uint16(MaxPublicAttemptCode), publicAttemptCode(MaxPublicAttemptCode))
	assert.Equal(t, uint16(0), publicAttemptCode(MaxPublicAttemptCode+1))
	assert.Equal(t, uint16(0), publicAttemptCode(math.MaxUint16))
}

// --- the attempt ledger ---

func ledgerStore(t *testing.T, opts ...SQLiteOption) (*SQLiteStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.db")
	s, err := NewSQLiteStore(path, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() }) //nolint:errcheck,gosec // test cleanup
	return s, path
}

func bindForTest(t *testing.T, s *SQLiteStore, id string, nodes ...attemptNodePolicy) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NoError(t, s.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		return bindAttemptRunTx(ctx, tx, id, false, "digest", nodes, time.Unix(100, 0).UnixNano())
	}))
}

func ledgerWrite(s *SQLiteStore, id string, fn func(context.Context, *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		return attemptLedgerWriteTx(ctx, tx, id, func() error { return fn(ctx, tx) })
	})
}

func insertEvent(ctx context.Context, tx *sql.Tx, id, node string, attempt int, kind AttemptKind) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO attempt_events (workflow_id, node_name, attempt, remaining, kind, at)
		VALUES (?, ?, ?, 0, ?, ?)`, id, node, attempt, kind, time.Unix(200, 0).UnixNano())
	return err
}

var nodeA = attemptNodePolicy{node: "a", policyVersion: "v1", maxAttempts: 3}

func TestAttemptLedger_BindCreatesNeverRowsAndAnAnchor(t *testing.T) {
	s, _ := ledgerStore(t)
	bindForTest(t, s, "wf", nodeA, attemptNodePolicy{node: "b", policyVersion: "v2", maxAttempts: 1})
	sum, err := s.AttemptSummary(context.Background(), "wf", "a")
	require.NoError(t, err)
	assert.Equal(t, AttemptSummary{WorkflowID: "wf", Node: "a", PolicyVersion: "v1", MaxAttempts: 3, Remaining: 3,
		State: AttemptStateNever}, sum)
	_, err = s.AttemptSummary(context.Background(), "wf", "zz")
	require.ErrorIs(t, err, ErrNotFound, "an unknown node differs from a never-run one")
	var rev, committed int64
	require.NoError(t, s.db.QueryRow(`SELECT attempt_rev FROM workflows WHERE id = 'wf'`).Scan(&rev))
	require.NoError(t, s.db.QueryRow(`SELECT committed_rev FROM attempt_runs WHERE workflow_id = 'wf'`).Scan(&committed))
	assert.Equal(t, [2]int64{1, 1}, [2]int64{rev, committed}, "the anchor and the binding agree at rest")
	jr, err := s.journalRevision("wf")
	require.NoError(t, err)
	assert.Equal(t, int64(1), jr, "binding is one ordinary journal revision")
	runs, err := s.AttemptRuns(context.Background(), "", 10)
	require.NoError(t, err)
	assert.Equal(t, []AttemptRun{{WorkflowID: "wf", Generation: 1}}, runs)
	var enabled int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM engine_features WHERE name = ?`, featureAttemptLedger).Scan(&enabled))
	assert.Equal(t, 1, enabled)

	s.mu.Lock()
	err = s.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		return bindAttemptRunTx(ctx, tx, "wf", false, "digest", []attemptNodePolicy{nodeA}, 1)
	})
	s.mu.Unlock()
	require.ErrorIs(t, err, ErrAttemptRunBound, "an id is bound once")
}

// Writers that do not maintain the ledger are refused on a bound run: this engine's public writers, and raw writes
// through a separate connection standing in for an older engine.
func TestAttemptLedger_RefusesWritersThatDoNotMaintainIt(t *testing.T) {
	s, path := ledgerStore(t)
	seed := NewWorkflowData("wf")
	seed.Set("k", "v")
	require.NoError(t, s.Save(seed))
	bindForTest(t, s, "wf", nodeA)
	before, err := s.journalRevision("wf")
	require.NoError(t, err)

	other := NewWorkflowData("wf")
	other.SetNodeStatus("a", Completed)
	require.ErrorIs(t, s.Save(other), ErrAttemptRunBound)
	require.ErrorIs(t, s.SaveCheckpoint(other), ErrAttemptRunBound)
	require.ErrorIs(t, s.Delete("wf"), ErrAttemptRunBound)
	after, err := s.journalRevision("wf")
	require.NoError(t, err)
	assert.Equal(t, before, after, "nothing was written")
	got, err := s.Load("wf")
	require.NoError(t, err)
	v, _ := got.Get("k")
	assert.Equal(t, "v", v)

	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer raw.Close() //nolint:errcheck // test
	for name, q := range map[string]string{
		"anchor update":       `UPDATE workflows SET updated_at = 1 WHERE id = 'wf'`,
		"anchor delete":       `DELETE FROM workflows WHERE id = 'wf'`,
		"ledger row update":   `UPDATE node_attempts SET used = 1 WHERE workflow_id = 'wf'`,
		"ledger row delete":   `DELETE FROM node_attempts WHERE workflow_id = 'wf'`,
		"ledger row insert":   `INSERT INTO node_attempts (workflow_id, node_name, policy_version, max_attempts, state) VALUES ('wf','x','v',1,1)`,
		"event insert":        `INSERT INTO attempt_events (workflow_id, node_name, attempt, remaining, kind, at) VALUES ('wf','a',1,2,1,1)`,
		"binding delete":      `DELETE FROM attempt_runs WHERE workflow_id = 'wf'`,
		"binding rev":         `UPDATE attempt_runs SET committed_rev = committed_rev + 5 WHERE workflow_id = 'wf'`,
		"binding digest":      `UPDATE attempt_runs SET digest = 'x' WHERE workflow_id = 'wf'`,
		"anchor bump skipped": `UPDATE workflows SET attempt_rev = attempt_rev + 2 WHERE id = 'wf'`,
	} {
		_, err := raw.Exec(q)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), sqlAttemptBoundMsg, name)
	}
}

func TestAttemptLedger_OneStartAndOneClosePerNumber(t *testing.T) {
	s, _ := ledgerStore(t)
	bindForTest(t, s, "wf", nodeA)
	require.NoError(t, ledgerWrite(s, "wf", func(ctx context.Context, tx *sql.Tx) error {
		if err := insertEvent(ctx, tx, "wf", "a", 1, AttemptStarted); err != nil {
			return err
		}
		return insertEvent(ctx, tx, "wf", "a", 1, AttemptRetrying)
	}))
	for _, k := range []AttemptKind{AttemptSucceeded, AttemptRetrying, AttemptFailed, AttemptExhausted,
		AttemptInterrupted, AttemptAbandoned} {
		err := ledgerWrite(s, "wf", func(ctx context.Context, tx *sql.Tx) error {
			return insertEvent(ctx, tx, "wf", "a", 1, k)
		})
		require.Error(t, err, "a second closing event (%v) for attempt 1", k)
	}
	require.Error(t, ledgerWrite(s, "wf", func(ctx context.Context, tx *sql.Tx) error {
		return insertEvent(ctx, tx, "wf", "a", 1, AttemptStarted)
	}), "a second Started for attempt 1")
	require.NoError(t, ledgerWrite(s, "wf", func(ctx context.Context, tx *sql.Tx) error {
		if err := insertEvent(ctx, tx, "wf", "a", 1, AttemptRebased); err != nil {
			return err
		}
		return insertEvent(ctx, tx, "wf", "a", 1, AttemptRebased)
	}), "rebases are separate transitions, not closing events")
	require.Error(t, ledgerWrite(s, "wf", func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE attempt_events SET code = 9 WHERE workflow_id = 'wf'`)
		return err
	}), "events are immutable")
}

// A ledger write that fails part-way rolls back as a whole: the anchor is not left advanced.
func TestAttemptLedger_FailedWriteRollsBackTheAnchor(t *testing.T) {
	s, _ := ledgerStore(t)
	bindForTest(t, s, "wf", nodeA)
	boom := errors.New("boom")
	require.ErrorIs(t, ledgerWrite(s, "wf", func(ctx context.Context, tx *sql.Tx) error {
		if err := insertEvent(ctx, tx, "wf", "a", 1, AttemptStarted); err != nil {
			return err
		}
		return boom
	}), boom)
	var rev, committed, events int64
	require.NoError(t, s.db.QueryRow(`SELECT attempt_rev FROM workflows WHERE id = 'wf'`).Scan(&rev))
	require.NoError(t, s.db.QueryRow(`SELECT committed_rev FROM attempt_runs WHERE workflow_id = 'wf'`).Scan(&committed))
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM attempt_events`).Scan(&events))
	assert.Equal(t, [3]int64{1, 1, 0}, [3]int64{rev, committed, events})
	require.NoError(t, ledgerWrite(s, "wf", func(context.Context, *sql.Tx) error { return nil }),
		"the ledger is still writable afterwards")
}

func TestAttemptLedger_RetiredIDIsReadOnlyAndNeverReused(t *testing.T) {
	s, _ := ledgerStore(t)
	bindForTest(t, s, "wf", nodeA)
	s.mu.Lock()
	err := s.fullTxLocked(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		return retireAttemptRunTx(ctx, tx, "wf")
	})
	s.mu.Unlock()
	require.NoError(t, err)
	runs, err := s.AttemptRuns(context.Background(), "", 10)
	require.NoError(t, err)
	assert.Empty(t, runs, "a retired run needs no recovery drive")
	require.ErrorIs(t, ledgerWrite(s, "wf", func(context.Context, *sql.Tx) error { return nil }), ErrAttemptRunBound)
	data := NewWorkflowData("wf")
	require.ErrorIs(t, s.Save(data), ErrAttemptRunBound, "a retired id is not reused")
	_, err = s.AttemptSummary(context.Background(), "wf", "a")
	require.NoError(t, err, "its history is kept")
}

// In Batched mode the FULL helper restores the configured synchronous mode afterwards.
func TestAttemptLedger_FullCommitRestoresTheConfiguredMode(t *testing.T) {
	s, _ := ledgerStore(t, WithSQLiteDurability(SQLiteBatched(4)))
	bindForTest(t, s, "wf", nodeA)
	var mode int
	require.NoError(t, s.db.QueryRow(`PRAGMA synchronous`).Scan(&mode))
	assert.Equal(t, 1, mode, "NORMAL again after the FULL ledger commit")
}

// pruneAttemptEventsForTest removes id's events up to through, as R7's maintenance will: in one ledger write that
// records the removed sequence per node and per run.
func pruneAttemptEventsForTest(t *testing.T, s *SQLiteStore, id string, through int64) {
	t.Helper()
	require.NoError(t, ledgerWrite(s, id, func(ctx context.Context, tx *sql.Tx) error {
		// The watermark is the greatest sequence actually removed (per node and per run), not the requested bound:
		// sequences are global, so the bound may name another run's event.
		if _, err := tx.ExecContext(ctx, `UPDATE node_attempts SET removed_through = MAX(removed_through, COALESCE((
			SELECT MAX(seq) FROM attempt_events e WHERE e.workflow_id = node_attempts.workflow_id
			  AND e.node_name = node_attempts.node_name AND e.seq <= ?), 0))
			WHERE workflow_id = ?`, through, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attempt_runs SET removed_through = MAX(removed_through, COALESCE((
			SELECT MAX(seq) FROM attempt_events e WHERE e.workflow_id = attempt_runs.workflow_id AND e.seq <= ?), 0))
			WHERE workflow_id = ?`, through, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM attempt_events WHERE workflow_id = ? AND seq <= ?`, id, through)
		return err
	}))
}

func TestAttemptEvents_PagingAndTruncation(t *testing.T) {
	s, _ := ledgerStore(t)
	ctx := context.Background()
	bindForTest(t, s, "w1", nodeA, attemptNodePolicy{node: "b", policyVersion: "v1", maxAttempts: 2})
	bindForTest(t, s, "w2", nodeA)
	// Interleave the two runs so the global sequence has gaps within each run.
	for i := 1; i <= 3; i++ {
		for _, id := range []string{"w1", "w2"} {
			require.NoError(t, ledgerWrite(s, id, func(ctx context.Context, tx *sql.Tx) error {
				return insertEvent(ctx, tx, id, "a", i, AttemptStarted)
			}))
		}
	}
	require.NoError(t, ledgerWrite(s, "w1", func(ctx context.Context, tx *sql.Tx) error {
		return insertEvent(ctx, tx, "w1", "b", 1, AttemptStarted)
	}))
	all, err := s.AttemptEvents(ctx, "w1", "", 0, 1000)
	require.NoError(t, err)
	require.Len(t, all.Events, 4)
	assert.False(t, all.Truncated)
	seqs := []uint64{all.Events[0].Sequence, all.Events[1].Sequence, all.Events[2].Sequence, all.Events[3].Sequence}
	assert.Equal(t, uint64(1), seqs[0])
	assert.Equal(t, uint64(3), seqs[1], "w2's events take the sequences between")

	page, err := s.AttemptEvents(ctx, "w1", "a", seqs[0], 1)
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	assert.Equal(t, seqs[1], page.Events[0].Sequence)
	assert.Equal(t, "a", page.Events[0].Node)
	assert.Equal(t, AttemptStarted, page.Events[0].Kind)
	assert.Equal(t, time.Unix(200, 0).UTC(), page.Events[0].At)

	// The first event of w2 has sequence 2: after=0 is not truncated by w1's numbering.
	w2, err := s.AttemptEvents(ctx, "w2", "a", 0, 10)
	require.NoError(t, err)
	assert.False(t, w2.Truncated)
	assert.Equal(t, uint64(2), w2.Events[0].Sequence)

	pruneAttemptEventsForTest(t, s, "w1", int64(seqs[1]))
	for _, c := range []struct {
		node      string
		after     uint64
		truncated bool
		n         int
	}{
		{"", 0, true, 2}, {"", seqs[0], true, 2}, {"", seqs[1], false, 2}, {"", seqs[3], false, 0},
		{"a", 0, true, 1}, {"a", seqs[1], false, 1}, {"b", 0, false, 1},
	} {
		p, err := s.AttemptEvents(ctx, "w1", c.node, c.after, 10)
		require.NoError(t, err)
		assert.Equal(t, c.truncated, p.Truncated, "node %q after %d", c.node, c.after)
		assert.Len(t, p.Events, c.n, "node %q after %d", c.node, c.after)
	}
	sum, err := s.AttemptSummary(ctx, "w1", "a")
	require.NoError(t, err)
	assert.Equal(t, seqs[1], sum.RemovedThrough)

	pruneAttemptEventsForTest(t, s, "w1", int64(seqs[3]))
	p, err := s.AttemptEvents(ctx, "w1", "a", 0, 10)
	require.NoError(t, err)
	assert.True(t, p.Truncated, "every detail removed: still reported truncated")
	assert.Empty(t, p.Events)
	_, err = s.AttemptSummary(ctx, "w1", "a")
	require.NoError(t, err, "the summary outlives its events")
	other, err := s.AttemptEvents(ctx, "w2", "", 0, 10)
	require.NoError(t, err)
	assert.Len(t, other.Events, 3, "pruning one run leaves another untouched")
}

func TestAttemptReaders_Validation(t *testing.T) {
	s, _ := ledgerStore(t)
	ctx := context.Background()
	for _, limit := range []int{0, -1, maxAttemptEventsPerPage + 1} {
		_, err := s.AttemptEvents(ctx, "wf", "", 0, limit)
		require.ErrorIs(t, err, ErrValidation)
		_, err = s.AttemptRuns(ctx, "", limit)
		require.ErrorIs(t, err, ErrValidation)
	}
	_, err := s.AttemptEvents(ctx, "wf", "", 0, 10)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.AttemptSummary(ctx, "wf", "a")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.AttemptSummary(ctx, "wf", "")
	require.ErrorIs(t, err, ErrValidation)
	_, err = s.AttemptEvents(ctx, "", "", 0, 10)
	require.Error(t, err)
	bindForTest(t, s, "wf", nodeA)
	p, err := s.AttemptEvents(ctx, "wf", "a", math.MaxUint64, 10)
	require.NoError(t, err)
	assert.Empty(t, p.Events)
}

func TestAttemptRuns_Pages(t *testing.T) {
	s, _ := ledgerStore(t)
	for _, id := range []string{"r3", "r1", "r2"} {
		bindForTest(t, s, id, nodeA)
	}
	first, err := s.AttemptRuns(context.Background(), "", 2)
	require.NoError(t, err)
	require.Len(t, first, 2)
	assert.Equal(t, []string{"r1", "r2"}, []string{first[0].WorkflowID, first[1].WorkflowID})
	rest, err := s.AttemptRuns(context.Background(), first[1].WorkflowID, 2)
	require.NoError(t, err)
	require.Len(t, rest, 1)
	assert.Equal(t, "r3", rest[0].WorkflowID)
}
