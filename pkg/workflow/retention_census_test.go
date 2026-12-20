//go:build unix

package workflow

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Independently enumerate the engine tables. A new component of the
// workflow ID space must either revoke proof or be classified here.
func TestRetention_Census(t *testing.T) {
	s, _ := retainedTestStore(t)
	rows, err := s.db.Query("SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	require.NoError(t, err)
	var tables []string
	for rows.Next() {
		var table string
		require.NoError(t, rows.Scan(&table))
		switch table {
		case "engine_features", "durability_barrier", "schedules", "schedule_registry", "store_identity", "type_policies",
			"retention_scope", "retention_clock", "retention_expiry", "retired_ids", "retention_families", "retention_legacy", "retention_policy", "family_members", "family_manifest", "family_delivery", "family_terminals", "member_terminals":
			continue
		}
		tables = append(tables, table)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Len(t, tables, 20)
	// Pin every column, including excluded tables and secondary keys.
	// A new reference (like work_queue.parent_id) needs explicit review.
	for table, expected := range map[string]string{
		"admission_receipts":  "request_id,fingerprint,workflow_id,created,committed_at,proposed_id",
		"attempt_events":      "seq,workflow_id,node_name,attempt,remaining,kind,reason,code,at,next_eligible,elapsed,elapsed_known",
		"attempt_resolutions": "workflow_id,node_name,attempt,generation,decision,key,requested_at,state,applied_seq",
		"attempt_runs":        "workflow_id,generation,queued,digest,active,committed_rev,removed_through,bound_at,node_count,manifest",
		"data_kv":             "workflow_id,key,kind,i_val,f_val,s_val",
		"direct_drives":       "workflow_id,store_id,generation,prepared_at,mode,state,epoch,active_epoch,active_owner,active_token,def_digest,cancel_at,cancel_reason,stop_trigger,outcome,terminal_at,drained_epoch,predecessor_unknown,last_renewal,renewal_epoch,renewal_token,w_rev,w_open,w_op,w_journal_rev",
		"direct_lease_steps":  "workflow_id,epoch,owner,token,expiry,rev",
		"direct_pin_receipts": "workflow_id,epoch,nonce",
		"dispatch_receipts":   "claim_seq,workflow_id,type,owner_id,token,executed,disposition,claimed_at",
		"drive_namespace":     "workflow_id,kind",
		"durability_barrier":  "id,n",
		"engine_features":     "name,enabled_at",
		"family_delivery":     "child,parent,generation,child_proof,parent_proof",
		"family_manifest":     "root,generation,ordinal,id,parent,kind,edge,branch",
		"family_members":      "id,root,generation,parent,kind,edge,branch,epoch,active,pin_handle,pin_owner,pin_token,pin_source,pin_grant",
		"family_terminals":    "seq,root,generation,family_rev,proof,journal_rev,epoch,terminal_at,retain_until,promised_ns,policy_rev,clock_epoch,sighted_at",
		"journal_revs":        "workflow_id,rev",
		"leases":              "workflow_id,owner_id,expiry,fencing_token,lease_rev,ready_rev",
		"member_terminals":    "proof,id,root,generation,epoch,journal_rev,authority,outcome,lease_token,receipt,queue_rev,direct_gen,pin_nonce,drained_epoch,attempt_gen,rollback,trigger_cause,terminal_at,undo_nodes,clock_epoch",
		"node_attempts":       "workflow_id,node_name,policy_version,max_attempts,used,reserved,gen,state,decided_at,delay,next_eligible,rebased_for,last_seq,removed_through",
		"nodes":               "workflow_id,node_name,status,output,has_output",
		"ready_runs":          "workflow_id,capability,compensable,halted,bound_at,retry",
		"retention_families":  "root,generation,member_count,family_rev,blocked,promised_ns,retain_until",
		"retention_scope":     "id,generation,seq,proof,journal_rev",
		"retention_clock":     "singleton,instance,cursor_key,epoch,suspended,confirmed,high,process,base",
		"retention_expiry":    "seq,id,generation,terminal_at,promised_ns,retain_until,gc_open",
		"retired_ids":         "id,generation,journal_rev",
		"retention_legacy":    "id",
		"retention_policy":    "singleton,cutover_token,token_floor,min_ns,receipt_ns,step_ns,rev",
		"schedule_decisions":  "schedule_id,sequence,generation,slot,reason,consumes,workflow_id,observed_at,next",
		"schedule_registry":   "schedule_id,last_generation,last_sequence",
		"schedules":           "id,kind,spec,target_type,next_fire_time,missed_policy,paused,created_at,updated_at,input,business_key,generation,revision,spec_digest,first_fire",
		"signals":             "workflow_id,sig_id,name,payload,enqueued_at",
		"store_identity":      "singleton,store_id",
		"type_policies":       "type,require_business_key,updated_at",
		"waits":               "workflow_id,node_name,fire_at",
		"work_queue":          "workflow_id,type,input,enqueued_at,state,attempts,updated_at,wq_rev,cancel_requested,parent_id,parent_signal,depth,parked,owner_host,business_key,child_version,claim_rev,ready_rev,sched_id,sched_seq,retry_rev,wake_at,poll_at,poll_base,decided_max,park_reason",
		// saga_debt (M26 R5) is a bit field, not a workflow ID reference; recordMember refuses a proof while it is set.
		"workflows": "id,rolling_back,trigger_cause,updated_at,saga_debt,attempt_rev",
	} {
		var cols string
		require.NoError(t, s.db.QueryRow("SELECT group_concat(name) FROM pragma_table_xinfo(?)", table).Scan(&cols))
		require.Equal(t, expected, cols, "review new columns for workflow ID references in %s", table)
	}
	// The optional generation is an attempt counter, never a workflow ID.
	var original, upgraded string
	const colsSQL = `SELECT group_concat(name) FROM pragma_table_xinfo('direct_drives')`
	require.NoError(t, s.db.QueryRow(colsSQL).Scan(&original))
	wf, ref := retryFixture(t, s, preparedID, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil })
	_, err = wf.ExecuteDrive(t.Context(), ref)
	require.NoError(t, err)
	require.NoError(t, s.db.QueryRow(colsSQL).Scan(&upgraded))
	require.Equal(t, original+",attempt_gen", upgraded)
	for _, table := range tables {
		for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
			var ddl string
			name := fmt.Sprintf("trg_retention_invalidate_%s_%s", table, event)
			require.NoError(t, s.db.QueryRow("SELECT sql FROM sqlite_schema WHERE name=? AND tbl_name=?", name, table).Scan(&ddl), name)
			require.Contains(t, ddl, "AFTER "+event+" ON "+table)
			require.Contains(t, ddl, "DELETE FROM member_terminals WHERE id=")
		}
	}
	// Every source including the second queue edge needs all three guards.
	for _, table := range tables {
		key := "workflow_id"
		if table == "workflows" {
			key = "id"
		}
		keys := []string{key}
		if table == "work_queue" {
			keys = append(keys, "parent_id")
		}
		for _, k := range keys {
			for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
				var ddl string
				name := fmt.Sprintf("trg_retired_%s_%s_%s", table, k, op)
				require.NoError(t, s.db.QueryRow("SELECT sql FROM sqlite_schema WHERE name=? AND tbl_name=?", name, table).Scan(&ddl), name)
				require.Contains(t, ddl, "BEFORE "+op+" ON "+table)
				require.Contains(t, ddl, "FROM retired_ids")
			}
		}
	}
	// M26 R5: the saga-debt guard on the queue table is not an invalidation trigger (it refuses a terminal flip while
	// a run owes debt, so no proof candidate arises from the flip it guards). It is installed lazily, by the first
	// write that records debt: a store that never owed any, like this one, has none.
	var debtGuards int
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='trigger' AND name='trg_wq_saga_debt_not_terminal'").Scan(&debtGuards))
	require.Zero(t, debtGuards)
	// Independently check the per-drive funnels. Count call sites, including
	// Tick's two paths. Detect a new entry or a lost hook even if that route
	// was not reached by today's behavioral tests.
	calls := map[string][]string{
		"retentionPage":      {"PruneTerminal", "ExpireReceipts"},
		"enableRetention":    {"EnableRetention"},
		"confirmClock":       {"ConfirmClock"},
		"commitStep":         {"sweep"},
		"finishDriveGrant":   {"Execute", "ExecuteResumable", "DeliverAndResume", "deliverAndResumeDurable", "RepairDeferred", "Tick"},
		"acquireDrive":       {"Execute", "ExecuteResumable", "DeliverAndResume", "deliverAndResumeDurable", "RepairDeferred", "Tick"},
		"executeLocked":      {"Execute", "ExecuteResumable", "DeliverAndResume", "deliverAndResumeDurable", "Tick", "Tick"},
		"openDurable":        {"executeDurableLocked", "RepairDeferred"},
		"executeReadyLocked": {"executeLocked", "enterQueuedLocked"},
		"pinDirectTx":        {"openDirectDrive"},
		"enqueueSubWorkflow": {"Execute", "EnqueueSubWorkflow"},
		"retainChild":        {"subworkflow.go/Execute", "subworkflow_parked.go/Execute", "subworkflow_queue.go/Execute", "fanout.go/driveBranch"},
		"publishMember":      {"finish", "settleTx", "finalize", "retentionFlip"},
		"retentionFlip":      {"flipState", "flipTerminalFenced"},
		"pinFamily":          {"acquireDrive"},
		"enrollRoot":         {"Claim", "pinFamily", "prepareDirectDrive", "reserveRawStart", "fireDueLocked"},
	}
	got := map[string][]string{}
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		require.NoError(t, err)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				var key string
				switch fun := call.Fun.(type) {
				case *ast.SelectorExpr:
					key = fun.Sel.Name
				case *ast.Ident:
					key = fun.Name
				}
				if _, checked := calls[key]; checked {
					name := fn.Name.Name
					if key == "retainChild" {
						name = file + "/" + name
					}
					got[key] = append(got[key], name)
				}
				return true
			})
		}
	}
	for k, want := range calls {
		require.ElementsMatch(t, want, got[k], k)
	}
}
