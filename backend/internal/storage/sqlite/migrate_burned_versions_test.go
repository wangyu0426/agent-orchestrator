package sqlite

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

// shippedMigrations freezes every migration version that has shipped in a
// release, mapped to its exact filename. Once a version number is recorded in
// a user's goose_db_version, any later file reusing that number is silently
// skipped and surfaces as an opaque 500 from a generated query (issue #3475:
// a burned version 40 skipped 0040_add_session_diff_base.sql and killed the
// session list). Renaming, renumbering, or deleting a shipped migration
// produces exactly that class of failure, so this list is append-only.
var shippedMigrations = map[int64]string{
	1:   "0001_init.sql",
	2:   "0002_remove_activity_source.sql",
	3:   "0003_add_session_display_name.sql",
	4:   "0004_scm_observer_schema.sql",
	5:   "0005_pr_last_nudge_signature.sql",
	6:   "0006_pr_session_changed_cdc.sql",
	7:   "0007_allow_implemented_harnesses.sql",
	8:   "0008_add_project_config.sql",
	9:   "0009_workspace_projects.sql",
	10:  "0010_add_first_signal_at.sql",
	11:  "0011_notifications.sql",
	12:  "0012_add_review_tables.sql",
	13:  "0013_review_run_unique_sha.sql",
	14:  "0014_review_run_retry_failed.sql",
	15:  "0015_telemetry_events.sql",
	16:  "0016_review_run_github_review_id.sql",
	17:  "0017_add_session_preview_url.sql",
	18:  "0018_review_run_delivered_at.sql",
	19:  "0019_add_session_preview_revision.sql",
	20:  "0020_review_run_unique_pr_sha.sql",
	21:  "0021_pr_reviews.sql",
	23:  "0023_review_run_retry_cancelled.sql",
	24:  "0024_session_rename_cdc.sql",
	25:  "0025_worker_idle_outbox.sql",
	26:  "0026_allow_fake_harness.sql",
	27:  "0027_shell_terminals.sql",
	28:  "0028_allow_scratch_projects.sql",
	29:  "0029_pr_reviews_body.sql",
	30:  "0030_session_cleanup_facts.sql",
	31:  "0031_notification_history_pagination.sql",
	32:  "0032_pr_state_changed_at.sql",
	33:  "0033_add_session_runtime_launch_id.sql",
	34:  "0034_add_session_workspace_repo_path.sql",
	35:  "0035_add_session_terminate_on_pr_merge.sql",
	36:  "0036_add_shell_terminal_session_id.sql",
	37:  "0037_drop_worker_idle_outbox.sql",
	38:  "0038_orchestrator_reengagement.sql",
	39:  "0039_drop_orchestrator_reengagement.sql",
	40:  "0040_add_session_diff_base.sql",
	41:  "0041_notification_resolution.sql",
	42:  "0042_review_run_unique_per_harness.sql",
	43:  "0043_add_session_pinned.sql",
	44:  "0044_backfill_review_run_batch_id.sql",
	47:  "0047_agent_model_catalog.sql",
	48:  "0048_review_agent_session_id.sql",
	49:  "0049_review_per_harness.sql",
	52:  "0052_model_usage.sql",
	53:  "0053_allow_muse_harness.sql",
	54:  "0054_allow_kimchi_harness.sql",
	66:  "0066_chat_session_mode.sql",
	67:  "0067_app_settings.sql",
	68:  "0068_conversation_turn_settings.sql",
	69:  "0069_conversation_compaction.sql",
	70:  "0070_command_output_and_diffs.sql",
	71:  "0071_conversation_usage.sql",
	72:  "0072_conversation_history_ops.sql",
	73:  "0073_conversation_provider_state.sql",
	74:  "0074_activity_kinds_mcp_and_auto_review.sql",
	75:  "0075_conversation_user_input.sql",
	76:  "0076_conversation_delivery_content_and_cost.sql",
	77:  "0077_cancelled_conversation_activities.sql",
	78:  "0078_session_interface_transitions.sql",
	79:  "0079_session_interface_transition_delivery.sql",
	80:  "0080_review_per_harness.sql",
	81:  "0081_browser_capability_verifier.sql",
	82:  "0082_allow_prime_agent_harness.sql",
	83:  "0083_reconcile_kimchi_prime_agent_harnesses.sql",
	84:  "0084_add_session_auto_inject_review.sql",
	85:  "0085_agent_switching.sql",
	86:  "0086_workspace_repo_default_branch.sql",
	87:  "0087_conversation_branches.sql",
	88:  "0088_add_auto_inject_ci_toggle.sql",
	89:  "0089_conversation_turn_promotion.sql",
	90:  "0090_workspace_git_status.sql",
	91:  "0091_session_auto_review.sql",
	92:  "0092_pr_reviews_target_sha.sql",
	93:  "0093_review_run_trigger_source.sql",
	94:  "0094_agent_switch_recovery.sql",
	95:  "0095_allow_omp_harness.sql",
	96:  "0096_session_worktree_base_ref.sql",
	97:  "0097_pr_provider_identity.sql",
	98:  "0098_session_native_identity_generation.sql",
	99:  "0099_interface_transition_notice_acknowledgement.sql",
	100: "0100_session_model.sql",
	101: "0101_conversation_provider_ownership_epochs.sql",
	102: "0102_canonical_usage.sql",
	103: "0103_review_run_cdc.sql",
	104: "0104_agent_inventory_cache.sql",
	105: "0105_default_session_mode_chat.sql",
	106: "0106_pr_comment_review_id.sql",
	107: "0107_recovered_conversation_turns.sql",
	108: "0108_conversation_retry_source.sql",
	109: "0109_session_latest_user_prompt_at.sql",
	110: "0110_approximate_conversation_branches.sql",
	111: "0111_pr_auto_inject_ci_cdc.sql",
	112: "0112_app_settings_cloud_offering.sql",
	113: "0113_usage_cost_estimation.sql",
	114: "0114_usage_cost_candidate_canonical_index.sql",
	115: "0115_usage_measurement_and_provider_usage.sql",
	116: "0116_usage_billing_provider_source.sql",
	117: "0117_allow_kimi_usage.sql",
	118: "0118_cancelled_conversation_turns.sql",
	119: "0119_finalize_completed_conversation_plans.sql",
	120: "0120_normalize_activity_last_at.sql",
	121: "0121_session_reviewer_agent_config.sql",
	122: "0122_drop_agent_inventory_cache.sql",
	123: "0123_agent_install_jobs.sql",
	124: "0124_codex_account_management.sql",
	125: "0125_agent_switch_failure_observability.sql",
	126: "0126_canonical_repository_identity.sql",
	127: "0127_session_permissions.sql",
	128: "0128_pr_author_avatar_url.sql",
	129: "0129_change_log_retention_index.sql",
	130: "0130_pr_review_partial.sql",
	131: "0131_repair_intermediate_pr_review_certainty.sql",
	132: "0132_conversation_opencode_mode.sql",
	133: "0133_shell_terminal_lifetime.sql",
	134: "0134_review_activity_state.sql",
	135: "0135_review_launch_id.sql",
	136: "0136_conversation_queued_edit_delivery.sql",
	137: "0137_conversation_edit_delivery.sql",
	138: "0138_conversation_edit_dispatch_boundary.sql",
	139: "0139_conversation_steer_delivery.sql",
	140: "0140_standalone_sessions.sql",
	141: "0141_conversation_checkpoint_provenance.sql",
	142: "0142_conversation_checkpoint_unsettled.sql",
	143: "0143_conversation_checkpoint_turn.sql",
	144: "0144_session_revision.sql",
	145: "0145_native_checkpoint_evidence.sql",
	146: "0146_codex_account_management_simplification.sql",
	147: "0147_native_history_provenance.sql",
	148: "0148_notification_dismissal.sql",
	149: "0149_reviewer_chat_conversations.sql",
	150: "0150_agent_model_catalog_cache_state.sql",
	151: "0151_global_agent_model_catalog_cdc.sql",
	152: "0152_session_effort.sql",
	153: "0153_reports.sql",
	154: "0154_report_delivery.sql",
	155: "0155_allow_unreal_agent_harness.sql",
	156: "0156_session_provisioning.sql",
	157: "0157_task_preparations.sql",
	158: "0158_prepared_worktree_creation_sha.sql",
	159: "0159_pr_discussion_comment_count.sql",
	160: "0160_pr_discussion_commenters.sql",
	161: "0161_automations.sql",
	162: "0162_drop_pr_discussion_columns.sql",
	163: "0163_allow_fx_harness.sql",
	164: "0164_allow_gemini_harness.sql",
	165: "0165_allow_mimo_code_harness.sql",
	166: "0166_allow_deepseek_harness.sql",
	167: "0167_allow_opencode_v2_harness.sql",
	168: "0168_cues.sql",
	169: "0169_reported_pr_cdc.sql",
	170: "0170_review_result_notifications.sql",
	171: "0171_shell_preview_capability.sql",
	172: "0172_client_task_requests.sql",
	173: "0173_chat_client_payload_hash.sql",
	174: "0174_conversation_account_cdc.sql",
	175: "0175_codex_subagent_activity.sql",
	176: "0176_claude_subagent_activity.sql",
	177: "0177_review_run_rerun_same_head.sql",
	178: "0178_archive_reviewers.sql",
	179: "0179_conversation_message_sender.sql",
	180: "0180_session_provision_steps.sql",
	181: "0181_session_artifacts.sql",
	185: "0185_worktree_startup_cues.sql",
	186: "0186_remove_cue_description.sql",
	187: "0187_remove_cue_startup_options.sql",
	// 188 removes the obsolete cue worktree-startup schema; project setup now
	// owns automatic workspace initialization.
	188: "0188_remove_worktree_startup_cues.sql",
	189: "0189_session_interaction.sql",
	190: "0190_session_hibernation.sql",
	191: "0191_session_branch_state.sql",
	192: "0192_allow_openhands_harness.sql",
	193: "0193_allow_codewhale_harness.sql",
	194: "0194_allow_command_code_harness.sql",
	195: "0195_session_requested_output.sql",
	196: "0196_session_artifact_versions.sql",
	197: "0197_detach_split_orchestrator_conversations.sql",
	198: "0198_harness_defaults.sql",
	199: "0199_conversation_message_continuation.sql",
	200: "0200_session_artifact_version_source.sql",
	202: "0202_allow_memcode_harness.sql",
	// 0203 was an unmerged Hermes candidate; retain its reservation.
	206: "0206_awake.sql",
	210: "0210_agent_accounts.sql",
	211: "0211_account_transitions.sql",
	212: "0212_session_runtime_released.sql",
	213: "0213_session_stale_binary.sql",
	214: "0214_app_settings_version_refresh.sql",
	215: "0215_session_harness_releases.sql",

	20261019142324385: "20261019142324385_allow_hermes_harness.sql",
	20261019220421171: "20261019220421171_usage_limit_auto_resume.sql",
	20261019220421514: "20261019220421514_usage_limit_reset_cdc.sql",
	20261020090353460: "20261020090353460_allow_ao_action_activity.sql",
	20261020131539535: "20261020131539535_provider_switching.sql",
	20261021051727800: "20261021051727800_conversation_batch_members.sql",
	20261021142844923: "20261021142844923_index_conversation_activity_provider_item_lookup.sql",
	20261021230230412: "20261021230230412_provider_events_session_index.sql",
	20261022054735000: "20261022054735000_device_model_catalogs.sql",
	20261022144835405: "20261022144835405_provider_events_turn_completed_index.sql",
	20261022172135175: "20261022172135175_session_branch_naming.sql",
	20261023055441558: "20261023055441558_automation_model_settings.sql",
	20261023123504180: "20261023123504180_app_settings_computer_use.sql",
	20261024194546592: "20261024194546592_conversation_messages_search.sql",
	20261026083409462: "20261026083409462_deepseek_chat_failure_code.sql",
	20261026185532680: "20261026185532680_usage_telemetry_measurements.sql",
	20261028124744441: "20261028124744441_telemetry_incremental_vacuum.sql",
	20261028224250364: "20261028224250364_usage_event_service_tier.sql",
	20261028233910979: "20261028233910979_agent_limit_readings.sql",
	20261029072736970: "20261029072736970_session_telemetry.sql",
	20261029191416441: "20261029191416441_session_num_floors.sql",
	20261030044053264: "20261030044053264_usage_telemetry_details.sql",
	20261030120740000: "20261030120740000_deleted_session_account_usage.sql",
	20261030141527623: "20261030141527623_session_end_telemetry_claim.sql",
	20261030182857119: "20261030182857119_session_cleanup_report_only.sql",
	20261030182857237: "20261030182857237_session_retention.sql",
	20261030182857344: "20261030182857344_session_delete_cdc.sql",
	20261030230920365: "20261030230920365_chat_account_handoff.sql",
	20261030234657125: "20261030234657125_app_settings_limit_history.sql",
	20261031021251693: "20261031021251693_session_interface_transitions_degraded_kind.sql",
	20261031173315209: "20261031173315209_usage_event_provider_message_id.sql",
	20261031173316629: "20261031173316629_usage_long_context_reprice.sql",
	20261101055144579: "20261101055144579_conversation_message_authored_by_user.sql",
	20261101145613011: "20261101145613011_repository_renames.sql",
	20261101192928401: "20261101192928401_add_shell_terminal_command_owner.sql",
	20261102100313400: "20261102100313400_lifetime_session_count.sql",
	20261102164353715: "20261102164353715_automation_template_metadata.sql",
	20261103000000000: "20261103000000000_session_import.sql",
	20261103030401452: "20261103030401452_open_usage_source_kinds.sql",
	20261103094403671: "20261103094403671_backfill_spanning_plan_copies.sql",
	20261105105237146: "20261105105237146_usage_repricing.sql",
	20261107181854835: "20261107181854835_session_delete_child_indexes.sql",
	20261109072438921: "20261109072438921_terminal_titles.sql",
	20261109120000000: "20261109120000000_conversation_turn_batch_delivery.sql",
	20261110172911382: "20261110172911382_conversation_turn_artifacts.sql",
	20261109094334974: "20261109094334974_session_artifacts.sql",
	20261028180000000: "20261028180000000_pr_details.sql",
	20261101102149555: "20261101102149555_pr_details_conversation.sql",
	20261109153109361: "20261109153109361_session_forks.sql",
	20261111145612313: "20261111145612313_pr_details_provider_updated_at.sql",
	20261113111818788: "20261113111818788_clear_switched_model_reroutes.sql",
	20261113173435236: "20261113173435236_session_search.sql",
	20261114072016988: "20261114072016988_drop_session_account_pins.sql",
	20261114182101000: "20261114182101000_session_accepted_delivery.sql",
	20261115050423095: "20261115050423095_allow_stakpak_harness.sql",
	20261115071147951: "20261115071147951_allow_docker_agent_harness.sql",
	20261115072651599: "20261115072651599_allow_minimax_code_harness.sql",
	20261124024118378: "20261124024118378_worker_quota_failover.sql",
	20261124061652631: "20261124061652631_terminate_on_pr_merge_default.sql",
	20261124063412660: "20261124063412660_worker_quota_route_order.sql",
	20261125023619438: "20261125023619438_reviewer_quota_deferral.sql",
	20261124225346234: "20261124225346234_terminal_turn_provider_id.sql",
	20261126073848851: "20261126073848851_session_sandbox.sql",
	20261127132043999: "20261127132043999_review_run_completed_at.sql",
	20261127173952793: "20261127173952793_pr_conversation_feedback.sql",
	20261128071216331: "20261128071216331_pr_conversation_feedback_unverified.sql",
	20261128104859986: "20261128104859986_github_review_provider_state.sql",
	20261128123128853: "20261128123128853_github_review_request_fingerprint.sql",
	20261128164625943: "20261128164625943_session_chat_controller_release.sql",
	20261128184549967: "20261128184549967_session_runtime_tree_release.sql",
	20261129144529174: "20261129144529174_tracker_dependency_graph_snapshots.sql",
	20261130002839453: "20261130002839453_dependency_graph_operations.sql",
	20261130121614160: "20261130121614160_dependency_graph_recovery_states.sql",
	20261130175115864: "20261130175115864_tracker_intake_quota_deferral.sql",
	20261201072728670: "20261201072728670_tracker_scheduled_intakes.sql",
	20261201124754090: "20261201124754090_session_publication_blocked.sql",
	20261201153251069: "20261201153251069_codex_efficiency.sql",
	20261201224140805: "20261201224140805_native_review_handoff.sql",
	20261202020958787: "20261202020958787_codex_efficiency_delivery_native_index.sql",
	20261202151720163: "20261202151720163_tracker_scheduled_intake_assignment.sql",
	20261207092648580: "20261207092648580_auto_review_round_budget.sql",
	20261213104421241: "20261213104421241_review_run_evidence_plan.sql",
	20261213120145831: "20261213120145831_review_pr_head_repo.sql",
	20261213235232373: "20261213235232373_review_finding_ledger.sql",
	20261214123408368: "20261214123408368_owner_review_authority.sql",
	20261214123455948: "20261214123455948_review_assessment_ingress.sql",
	20261215012402095: "20261215012402095_strict_review_shadow_evaluation.sql",
	20261215101936903: "20261215101936903_strict_review_pilot_control.sql",
	20261215221141441: "20261215221141441_strict_review_receipts_and_hold_adjudication.sql",
	20261216005641470: "20261216005641470_review_ledger_verified_coverage_head.sql",
	20261216041436898: "20261216041436898_review_evidence_capture_state.sql",
	20261223222638342: "20261223222638342_task_ledger.sql",
	20261224010000000: "20261224010000000_boot_epoch.sql",
	20261224022644946: "20261224022644946_command_intent_outbox.sql",
	20261224032808907: "20261224032808907_pr_pending_reactions.sql",
	20261224042000123: "20261224042000123_launch_claims.sql",
	20261224065159490: "20261224065159490_launch_settlement.sql",
	20261224081153421: "20261224081153421_drain_barriers.sql",
	20261224233943331: "20261224233943331_ci_infra_incidents.sql",
	20261228061937808: "20261228061937808_review_run_session_head_index.sql",
	20261231012849570: "20261231012849570_auto_merge.sql",
}

// burnedVersion reports version numbers that must never be (re)used: they
// shipped in a release and were then deleted, so real installs have them
// recorded as applied while this repository ships no file with that number. A
// new file claiming one would be skipped silently there.
//
//   - 22 shipped in a nightly (#2412) and was deleted by the revert.
//
// Beware of the adjacent hazard this cannot catch: at least one field profile
// has versions 40 through 51 recorded as applied by a foreign build
// (#3475/#3476), so migrations numbered up to 0051 are skipped there entirely.
// Any such migration whose schema the generated queries depend on must add a
// schemaRepairs entry in db.go.
func burnedVersion(v int64) bool {
	// 203 was used by the historical Hermes candidate and must not be reused.
	// 20261021083138547 and 20261114173247220 were used by unmerged Docker Agent
	// builds before the migration moved above main's latest version.
	return v == 22 || v == 203 || v == 20261021083138547 || v == 20261114173247220
}

// TestMigrationVersionLedger enforces the append-only migration ledger: every
// migration file has exactly one entry in shippedMigrations (adding a
// migration means appending its entry in the same change, where a review can
// see the claimed number), no shipped file is renamed or deleted, and no file
// reuses a burned number. Renumbering or deleting a released migration is what
// produces silently-skipped migrations and unexplainable 500s months later
// (issue #3475).
func TestMigrationVersionLedger(t *testing.T) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}

	present := map[int64]string{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		version, err := goose.NumericComponent(e.Name())
		if err != nil {
			t.Errorf("migration %q has no version goose can parse: %v", e.Name(), err)
			continue
		}
		// Two files claiming one number is the failure this ledger exists to
		// prevent, and it is easy to reach from a branch: goose refuses to
		// start at all, so it takes down the daemon rather than one query.
		if other, clash := present[version]; clash {
			t.Errorf("migrations %q and %q both claim version %d: goose refuses to start on a duplicate version",
				other, e.Name(), version)
		}
		present[version] = e.Name()

		if burnedVersion(version) {
			t.Errorf("migration %q claims burned version %d: that number is recorded as applied on real installs, so this file would be skipped silently there; use a fresh number",
				e.Name(), version)
			continue
		}
		shipped, ok := shippedMigrations[version]
		switch {
		case ok && shipped != e.Name():
			t.Errorf("migration version %d was renamed from %q to %q: installs that already applied it will never run the new file", version, shipped, e.Name())
		case !ok:
			t.Errorf("migration %q (version %d) is not in the shippedMigrations ledger; append it in the same change so the claimed number is reviewed",
				e.Name(), version)
		}
	}

	for version, name := range shippedMigrations {
		if _, ok := present[version]; !ok {
			t.Errorf("ledgered migration %q (version %d) was deleted: installs that have not applied it yet will silently miss its schema, and the number is burned for reuse", name, version)
		}
	}
}

func TestReconcileMiMoHarnessConstraintAfterBurnedVersion(t *testing.T) {
	db := openMigratedDatabaseCopy(t, 164)
	if _, err := db.Exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (165, 1)`); err != nil {
		t.Fatalf("seed burned MiMo migration: %v", err)
	}
	var schema string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'sessions'`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(schema, "'mimo-code'") {
		t.Fatal("burned migration unexpectedly added MiMo Code")
	}
	if err := migrate(db); err != nil {
		t.Fatalf("migrate burned MiMo profile: %v", err)
	}
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'sessions'`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(schema, "'fx'") || !strings.Contains(schema, "'gemini'") || !strings.Contains(schema, "'mimo-code'") {
		t.Fatalf("repaired sessions constraint lost fx, Gemini, or MiMo Code: %s", schema)
	}
	if err := reconcileHarnessConstraint(db); err != nil {
		t.Fatalf("repeat repair: %v", err)
	}
}

// A concurrently approved branch can claim the next free number first, so this
// branch's migrations have to survive being applied to a database that already
// records a version they never shipped. goose runs with WithAllowMissing, which
// is what makes the resulting gap harmless.
func TestMigrationsApplyOverAForeignInterleavedVersion(t *testing.T) {
	db := openMigratedDatabaseCopy(t, 103)

	// Stand in for the other branch's migration: applied here, absent from this
	// tree, and numbered below everything this branch adds.
	if _, err := db.Exec(
		`INSERT INTO goose_db_version (version_id, is_applied) VALUES (104, 1)`,
	); err != nil {
		t.Fatalf("seed foreign migration: %v", err)
	}

	if err := migrate(db); err != nil {
		t.Fatalf("migrate over a foreign interleaved version: %v", err)
	}
	for table, wantColumns := range expectedUsageTableColumns {
		if got := tableColumns(t, db, table); !reflect.DeepEqual(got, wantColumns) {
			t.Errorf("%s columns = %v, want %v", table, got, wantColumns)
		}
	}
	var duplicates int
	if err := db.QueryRow(`
SELECT COUNT(*) FROM (
    SELECT version_id FROM goose_db_version GROUP BY version_id HAVING COUNT(*) > 1
)`).Scan(&duplicates); err != nil || duplicates != 0 {
		t.Fatalf("duplicate applied versions = %d, err = %v", duplicates, err)
	}
	if err := migrate(db); err != nil {
		t.Fatalf("repeat migration over a foreign interleaved version: %v", err)
	}
}

// TestSessionListSucceedsOnBurnedMigrationHistory reproduces the #3475/#3476
// field profile: goose_db_version already records versions 40 through 51
// (written by a foreign build), so goose silently skips the real
// 0040_add_session_diff_base.sql and the sessions table lacks the diff-base
// columns. Startup schema reconciliation must repair the physical schema so
// the session list works instead of returning 500 INTERNAL_ERROR.
func TestSessionListSucceedsOnBurnedMigrationHistory(t *testing.T) {
	db := openMigratedDatabaseCopy(t, 39) // the real 0040 has not run; diff-base columns are absent
	for v := 40; v <= 51; v++ {
		if _, err := db.Exec(
			`INSERT INTO goose_db_version (version_id, is_applied) VALUES (?, 1)`, v,
		); err != nil {
			t.Fatalf("seed burned version %d: %v", v, err)
		}
	}

	if err := migrate(db); err != nil {
		t.Fatalf("migrate burned profile: %v", err)
	}

	ctx := t.Context()
	store := sqlitestore.NewStore(db, db)
	if _, err := db.Exec(`
INSERT INTO projects (
	id, path, repo_origin_url, display_name, registered_at, config, kind
) VALUES (?, ?, ?, ?, ?, ?, ?)
`,
		"mer",
		`C:\src\mer`,
		"https://example.com/mer.git",
		"Mer",
		"2026-07-23T00:00:00Z",
		`{"worker":{"agent":"claude-code"}}`,
		"single_repo",
	); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	rec := domain.SessionRecord{
		ProjectID: "mer",
		Kind:      domain.KindWorker,
		Harness:   domain.HarnessClaudeCode,
		Activity:  domain.Activity{State: domain.ActivityActive},
		Metadata: domain.SessionMetadata{
			Branch:        "ao/mer-1/root",
			WorkspacePath: `C:\Users\mer\.ao\data\worktrees\mer\mer-1`,
			DiffBaseSHA:   "0f0e0d0c0b0a09080706050403020100ffeeddcc",
			DiffBaseRef:   "refs/remotes/origin/main",
		},
	}
	created, err := store.CreateSession(ctx, rec)
	if err != nil {
		t.Fatalf("create session on repaired schema: %v", err)
	}

	sessions, err := store.ListAllSessions(ctx)
	if err != nil {
		t.Fatalf("session list on burned profile: %v", err)
	}
	if len(sessions) != 1 || sessions[0].ID != created.ID {
		t.Fatalf("sessions = %+v, want the created session", sessions)
	}
	if sessions[0].Metadata.DiffBaseSHA != rec.Metadata.DiffBaseSHA || sessions[0].Metadata.DiffBaseRef != rec.Metadata.DiffBaseRef {
		t.Fatalf("diff base metadata = (%q, %q), want it round-tripped",
			sessions[0].Metadata.DiffBaseSHA, sessions[0].Metadata.DiffBaseRef)
	}
	now := time.Date(2026, 7, 23, 0, 0, 0, 0, time.UTC)
	if err := store.UpsertReview(ctx, domain.Review{
		ID:               "review-1",
		SessionID:        created.ID,
		ProjectID:        "mer",
		Harness:          domain.ReviewerCodex,
		ReviewerHandleID: "review-mer-1",
		AgentSessionID:   "reviewer-native-1",
		CreatedAt:        now,
		UpdatedAt:        now,
	}); err != nil {
		t.Fatalf("upsert review on repaired schema: %v", err)
	}
	review, ok, err := store.GetReviewBySessionAndHarness(ctx, created.ID, domain.ReviewerCodex)
	if err != nil {
		t.Fatalf("get review on repaired schema: %v", err)
	}
	if !ok || review.AgentSessionID != "reviewer-native-1" {
		t.Fatalf("review = %+v, ok=%v, want persisted reviewer native id", review, ok)
	}

	// The repair is idempotent: a second startup on the repaired database (and
	// on any healthy database) is a no-op, never a duplicate-column error.
	if err := migrate(db); err != nil {
		t.Fatalf("repeat migrate on repaired schema: %v", err)
	}
	for table, want := range map[string][]string{
		"sessions":      {"diff_base_sha", "diff_base_ref", "reviewer_harness", "browser_capability_verifier", "auto_inject_review", "auto_inject_ci", "controller_released_generation", "runtime_tree_released_launch_id"},
		"pr":            {"auto_inject_ci"},
		"notifications": {"resolved_at"},
	} {
		for _, column := range want {
			var columns int
			if err := db.QueryRow(
				`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column,
			).Scan(&columns); err != nil {
				t.Fatal(err)
			}
			if columns != 1 {
				t.Fatalf("%s.%s count = %d, want exactly 1 after repair", table, column, columns)
			}
		}
	}
}

func TestMigrateVerifiedCoverageHeadBackfillAndFailClosed(t *testing.T) {
	db := openMigratedDatabaseCopy(t, 20261215221141441)
	headA := strings.Repeat("a", 40)
	headB := strings.Repeat("b", 40)
	base := strings.Repeat("1", 40)

	if _, err := db.Exec(`INSERT INTO projects (id, path, repo_origin_url, display_name, registered_at, config, kind)
		VALUES ('proj-mig', '/tmp/proj-mig', 'https://github.com/acme/repo.git', 'Mig', '2026-12-15T00:00:00Z', '{}', 'single_repo')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions (id, project_id, num, kind, harness, activity_last_at, branch, workspace_path, created_at, updated_at)
		VALUES ('sess-mig', 'proj-mig', 1, 'worker', 'fake', '2026-12-15T00:00:00Z', 'ao/mig/1', '/tmp/ws', '2026-12-15T00:00:00Z', '2026-12-15T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO review (id, session_id, project_id, harness, pr_url, created_at, updated_at)
		VALUES ('rev-mig', 'sess-mig', 'proj-mig', 'codex', 'https://github.com/acme/repo/pull/1', '2026-12-15T00:00:00Z', '2026-12-15T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}

	qualifiedEvidence := func(planDigest, outcome string) string {
		if outcome != "" {
			return fmt.Sprintf(`{"strictPlanDigest":%q,"reviewPlan":{"coverageOutcome":%q}}`, planDigest, outcome)
		}
		return fmt.Sprintf(`{"strictPlanDigest":%q}`, planDigest)
	}
	qualifiedBasis := func(planDigest, policyDigest, verdict string) string {
		return fmt.Sprintf(`{"Authority":{"planDigest":%q},"Record":{"Scope":"full","QualificationVersion":1,"QualificationDigest":"qual-digest","PolicyDigest":%q,"VerifiedCoverage":["component:review-ledger"],"HoldReasons":null},"Decision":{"Verdict":%q}}`,
			planDigest, policyDigest, verdict)
	}
	insertRun := func(id, prURL, sha, status, verdict, evidenceJSON string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO review_run (id, review_id, session_id, harness, pr_url, target_sha, status, verdict, review_evidence_json, created_at)
			VALUES (?, 'rev-mig', 'sess-mig', 'codex', ?, ?, ?, ?, ?, '2026-12-15T00:00:00Z')`,
			id, prURL, sha, status, verdict, evidenceJSON); err != nil {
			t.Fatal(err)
		}
	}
	insertTransition := func(tid string, pr int, rev int64, runID, headSHA, planDigest, policyDigest string, covRev int64, basisJSON string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO pr_review_finding_transition (
			transition_id, provider, host, repository, pr_number, ledger_revision, ordinal,
			finding_id, transition, run_id, head_sha, policy_digest, coverage_revision, plan_digest,
			from_state, to_state, decision_basis_json
		) VALUES (?, 'github', 'github.com', 'acme/repo', ?, ?, 0, '', 'assessment', ?, ?, ?, ?, ?, '', 'accepted', ?)`,
			tid, pr, rev, runID, headSHA, policyDigest, covRev, planDigest, basisJSON); err != nil {
			t.Fatal(err)
		}
	}

	// PR 1: qualified full accepted coverage_revision=1 at headA, followed by a held run at headB
	// (so target_sha became headB while coverage_revision stayed 1).
	insertRun("run-1a", "https://github.com/acme/repo/pull/1", headA, "complete", "approved", qualifiedEvidence("plan-a", "complete"))
	insertRun("run-1b", "https://github.com/acme/repo/pull/1", headB, "cancelled", "", qualifiedEvidence("plan-b", "held"))
	if _, err := db.Exec(`INSERT INTO pr_review_finding_ledger (
		provider, host, repository, pr_number, revision, base_sha, target_sha,
		policy_owner_id, policy_revision, policy_digest, coverage_revision, plan_digest, hold_active, hold_reason
	) VALUES ('github', 'github.com', 'acme/repo', 1, 2, ?, ?, 'owner', 'r1', 'p1', 1, 'plan-b', 1, 'trusted_receipt_unavailable')`,
		base, headB); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO pr_review_finding_submission (
		run_id, provider, host, repository, pr_number, base_sha, target_sha,
		policy_owner_id, policy_revision, policy_digest, coverage_revision, plan_digest,
		expected_revision, ledger_revision, request_digest, result_status, result_verdict, assessment_json, receipt_json
	) VALUES
		('run-1a', 'github', 'github.com', 'acme/repo', 1, ?, ?, 'owner', 'r1', 'p1', 1, 'plan-a', 0, 1, 'dig-a', 'accepted', 'approved', '{}', '{}'),
		('run-1b', 'github', 'github.com', 'acme/repo', 1, ?, ?, 'owner', 'r1', 'p1', 2, 'plan-b', 1, 2, 'dig-b', 'held', '', '{}', '{}')`,
		base, headA, base, headB); err != nil {
		t.Fatal(err)
	}
	insertTransition("tr-1a", 1, 1, "run-1a", headA, "plan-a", "p1", 1, qualifiedBasis("plan-a", "p1", "approved"))

	// PR 2: held submission that previously wrote coverage_revision=1 without an accepted submission -> must fail closed ('').
	insertRun("run-2a", "https://github.com/acme/repo/pull/2", headA, "complete", "", "")
	if _, err := db.Exec(`INSERT INTO pr_review_finding_ledger (
		provider, host, repository, pr_number, revision, base_sha, target_sha,
		policy_owner_id, policy_revision, policy_digest, coverage_revision, plan_digest, hold_active, hold_reason
	) VALUES ('github', 'github.com', 'acme/repo', 2, 1, ?, ?, 'owner', 'r1', 'p1', 1, 'plan-2', 1, 'held')`,
		base, headA); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO pr_review_finding_submission (
		run_id, provider, host, repository, pr_number, base_sha, target_sha,
		policy_owner_id, policy_revision, policy_digest, coverage_revision, plan_digest,
		expected_revision, ledger_revision, request_digest, result_status, result_verdict, assessment_json, receipt_json
	) VALUES ('run-2a', 'github', 'github.com', 'acme/repo', 2, ?, ?, 'owner', 'r1', 'p1', 1, 'plan-2', 0, 1, 'dig-2a', 'held', '', '{}', '{}')`,
		base, headA); err != nil {
		t.Fatal(err)
	}

	// PR 3: coverage_revision=0 -> stays ''.
	if _, err := db.Exec(`INSERT INTO pr_review_finding_ledger (
		provider, host, repository, pr_number, revision, base_sha, target_sha,
		policy_owner_id, policy_revision, policy_digest, coverage_revision, plan_digest, hold_active, hold_reason
	) VALUES ('github', 'github.com', 'acme/repo', 3, 1, ?, ?, 'owner', 'r1', 'p1', 0, 'plan-3', 1, 'held')`,
		base, headA); err != nil {
		t.Fatal(err)
	}

	// PR 4: historical unqualified (non-full Prepare) accepted submission with coverage_revision=1 -> must fail closed ('').
	insertRun("run-4a", "https://github.com/acme/repo/pull/4", headA, "complete", "approved", `{"fullEvidence":{"targetSha":"`+headA+`"}}`)
	if _, err := db.Exec(`INSERT INTO pr_review_finding_ledger (
		provider, host, repository, pr_number, revision, base_sha, target_sha,
		policy_owner_id, policy_revision, policy_digest, coverage_revision, plan_digest, hold_active, hold_reason
	) VALUES ('github', 'github.com', 'acme/repo', 4, 1, ?, ?, 'owner', 'r1', 'p1', 1, 'plan-4', 0, '')`,
		base, headA); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO pr_review_finding_submission (
		run_id, provider, host, repository, pr_number, base_sha, target_sha,
		policy_owner_id, policy_revision, policy_digest, coverage_revision, plan_digest,
		expected_revision, ledger_revision, request_digest, result_status, result_verdict, assessment_json, receipt_json
	) VALUES ('run-4a', 'github', 'github.com', 'acme/repo', 4, ?, ?, 'owner', 'r1', 'p1', 1, 'plan-4', 0, 1, 'dig-4a', 'accepted', 'approved', '{}', '{}')`,
		base, headA); err != nil {
		t.Fatal(err)
	}
	insertTransition("tr-4a", 4, 1, "run-4a", headA, "plan-4", "p1", 1, `{"basis":"unqualified prepare"}`)

	// PR 5: qualified submission at headA (rev 1) followed by an unqualified accepted submission at headB (rev 2, same coverage_revision=1)
	// -> must select qualified headA, never unqualified headB.
	insertRun("run-5a", "https://github.com/acme/repo/pull/5", headA, "complete", "changes_requested", qualifiedEvidence("plan-5a", ""))
	insertRun("run-5b", "https://github.com/acme/repo/pull/5", headB, "complete", "approved", `{"reviewPlan":{"coverageOutcome":"complete"}}`)
	if _, err := db.Exec(`INSERT INTO pr_review_finding_ledger (
		provider, host, repository, pr_number, revision, base_sha, target_sha,
		policy_owner_id, policy_revision, policy_digest, coverage_revision, plan_digest, hold_active, hold_reason
	) VALUES ('github', 'github.com', 'acme/repo', 5, 2, ?, ?, 'owner', 'r1', 'p1', 1, 'plan-5b', 0, '')`,
		base, headB); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO pr_review_finding_submission (
		run_id, provider, host, repository, pr_number, base_sha, target_sha,
		policy_owner_id, policy_revision, policy_digest, coverage_revision, plan_digest,
		expected_revision, ledger_revision, request_digest, result_status, result_verdict, assessment_json, receipt_json
	) VALUES
		('run-5a', 'github', 'github.com', 'acme/repo', 5, ?, ?, 'owner', 'r1', 'p1', 1, 'plan-5a', 0, 1, 'dig-5a', 'accepted', 'changes_requested', '{}', '{}'),
		('run-5b', 'github', 'github.com', 'acme/repo', 5, ?, ?, 'owner', 'r1', 'p1', 1, 'plan-5b', 1, 2, 'dig-5b', 'accepted', 'approved', '{}', '{}')`,
		base, headA, base, headB); err != nil {
		t.Fatal(err)
	}
	insertTransition("tr-5a", 5, 1, "run-5a", headA, "plan-5a", "p1", 1, qualifiedBasis("plan-5a", "p1", "changes_requested"))
	insertTransition("tr-5b", 5, 2, "run-5b", headB, "plan-5b", "p1", 1, `{"basis":"unqualified prepare"}`)

	if err := migrate(db); err != nil {
		t.Fatalf("migrate verified_coverage_head_sha: %v", err)
	}

	checkRow := func(pr int, wantTarget, wantVerified string, wantCovRev int64) {
		t.Helper()
		var target, verified string
		var covRev int64
		if err := db.QueryRow(`SELECT target_sha, verified_coverage_head_sha, coverage_revision FROM pr_review_finding_ledger WHERE pr_number = ?`, pr).
			Scan(&target, &verified, &covRev); err != nil {
			t.Fatal(err)
		}
		if target != wantTarget || verified != wantVerified || covRev != wantCovRev {
			t.Fatalf("PR #%d = (target=%q, verified=%q, covRev=%d), want (%q, %q, %d)",
				pr, target, verified, covRev, wantTarget, wantVerified, wantCovRev)
		}
	}
	checkRow(1, headB, headA, 1)
	checkRow(2, headA, "", 1)
	checkRow(3, headA, "", 0)
	checkRow(4, headA, "", 1)
	checkRow(5, headB, headA, 1)
}
