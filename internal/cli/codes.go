package cli

// Codes reused across application packages have named declarations so their
// machine-readable values share one stable contract.
const (
	CodeDependencyNeedsAttention     = "dependency_needs_attention"
	CodeLocalDependency              = "local_dependency"
	CodeLocalSourceUnauthorized      = "local_source_unauthorized"
	CodeLocalSourceUnavailable       = "local_source_unavailable"
	CodeLocalSourceChanged           = "local_source_changed"
	CodeLocalAuthorizationUnwritable = "local_authorization_unwritable"
	CodeAmbiguousTesslVersion        = "ambiguous_tessl_version"
	CodeDependencyHoldResumable      = "dependency_hold_resumable"
	CodeTesslSnapshotPin             = "tessl_snapshot_pin"
	CodeHoldUnsupported              = "hold_unsupported"
	CodeEffectiveMismatch            = "effective_mismatch"
	CodeFinalizationConflict         = "finalization_conflict"
	CodeFinalizationFailed           = "finalization_failed"
	CodeMappingConflict              = "mapping_conflict"
	CodeAgentPluginWarning           = "agent_plugin_warning"
	CodeArchiveCacheUnavailable      = "package_archive_cache_unavailable"
	CodeSelectedAgentsNotRealized    = "selected_agents_not_realized"
	CodeSelectedAgentsChanged        = "selected_agents_changed"
	CodePendingTransaction           = "pending_transaction"
	CodeProjectStateConflict         = "project_state_conflict"
	CodeRecoveryConflict             = "recovery_conflict"
	CodeSourceNotPublished           = "source_not_published"
	CodeSourceNotAPackage            = "source_not_a_package"
	CodeTesslManifestAbsent          = "tessl_manifest_absent"
	CodeTesslVersionUnavailable      = "tessl_version_unavailable"
	CodeTransactionBusy              = "transaction_busy"
	CodeTransactionLockUnavailable   = "transaction_lock_unavailable"
	CodeUnmappedPackage              = "unmapped_package"
	CodeUnsupportedJournalVersion    = "unsupported_journal_version"
	CodeVendorCollision              = "vendor_collision"
	CodeVendorEscape                 = "vendor_escape"
)

// RefusalCodes is the complete, stable set of machine-readable codes that can
// describe a non-successful operation. Each code has a command remedy in the
// troubleshooting reference.
var RefusalCodes = []string{
	"project_access_failed",
	"invalid_options",
	"invalid_plan",
	"receipt_conflict",
	"source_changed",
	"transaction_conflict",
	"unsafe_path",
	"unsupported_file_mode",
	"unsupported_semantic_conversion",

	CodeLocalSourceUnauthorized, CodeLocalSourceUnavailable, CodeLocalSourceChanged, CodeLocalAuthorizationUnwritable,
	"adapter_realization_failed",
	"agent_widening",
	"ambiguous_manifest",
	"ambiguous_tag",
	CodeAmbiguousTesslVersion,
	"artifact_not_in_package",
	"config_conflict",
	CodeDependencyNotDeclared,
	"dependency_operation_failed",
	"dirty_worktree",
	"downgrade_cancelled",
	CodeHoldUnsupported,
	CodeDowngradeChoiceRequired,
	"duplicate_activation_path",
	"duplicate_artifact_id",
	"duplicate_config_entry",
	"duplicate_include",
	CodeEffectiveMismatch,
	"finalization_blocked",
	CodeFinalizationConflict,
	CodeFinalizationFailed,
	"foreign_draft_release",
	"freshness_auth",
	"freshness_conflict",
	"freshness_lock_release_failed",
	"freshness_offline",
	"freshness_state_unwritable",
	"freshness_update_failed",
	"git_access_failed",
	"include_cycle",
	"incompatible_package",
	"invalid_artifact_id",
	"invalid_artifact_type",
	"invalid_executable_mode",
	"invalid_exclude",
	"invalid_evals",
	"invalid_hook_tool",
	"invalid_include",
	"invalid_native_event",
	"invalid_os",
	"invalid_package_name",
	"invalid_path",
	"invalid_plugin_manifest",
	"invalid_rule_activation",
	"invalid_skill_tree",
	"invalid_source",
	"invalid_version",
	"json_encoding_failed",
	"malformed_frontmatter",
	"manifest_conflict",
	CodeMappingConflict,
	"mapping_file_invalid",
	"marker_conflict",
	"migrate_failed",
	"no_agent_selected",
	"no_artifacts",
	"no_publishable_tag",
	"no_skill_agent",
	"not_implemented",
	"operation_failed",
	"review_response_invalid",
	"review_runner_unavailable",
	"skill_conflict",
	"skill_discovery_failed",
	"skill_lint_failed",
	"skill_operation_cancelled",
	"skill_read_failed",
	"skill_review_failed",
	"skill_root_failed",
	"output_failed",
	"ownership_conflict",
	"package_directory_not_found",
	"path_not_found",
	CodePendingTransaction,
	CodeProjectStateConflict,
	"publish_failed",
	"realization_changes",
	"tracked_realization_unverified",
	"realization_conflict",
	"realization_failed",
	CodeRecoveryConflict,
	"release_already_exists",
	"release_upload_failed",
	"remaining_packages_unavailable",
	"required",
	"root_skill_requires_manual_migration",
	"setup_cancelled",
	"setup_failed",
	CodeSourceNotAPackage,
	CodeSourceNotPublished,
	"tag_commit_mismatch",
	"tag_not_pushed",
	"tag_version_mismatch",
	CodeTesslManifestAbsent,
	"tessl_owned_target",
	CodeTesslVersionUnavailable,
	CodeTransactionBusy,
	CodeTransactionLockUnavailable,
	"unknown_field",
	"unmapped_field",
	CodeUnmappedPackage,
	"unpublishable_content",
	"unpublishable_path",
	"unresolved_include",
	"unsupported_adapter_capability",
	"unsupported_hook_event",
	CodeUnsupportedJournalVersion,
	"unsupported_schema_version",
	"usage",
	CodeVendorCollision,
	CodeVendorEscape,
	"vendor_source_read_only",
}

// NoticeCodes is the complete, stable set of machine-readable codes that
// describe an observation: an exit-zero notice, or one that accompanies an
// application error.
var NoticeCodes = []string{
	"adapter_hook_skipped",
	CodeDependencyNeedsAttention,
	"eval_preview",
	"eval_activation_unverified",
	"ambiguous_legacy_git_exclusion",
	CodeLocalDependency,
	"ambiguous",
	"applied_evidence_unavailable",
	CodeDependencyHoldResumable,
	"detected_agent_not_selected",
	CodeSelectedAgentsNotRealized,
	CodeSelectedAgentsChanged,
	developmentBuildCode,
	"directory_cleanup_skipped",
	CodeTesslSnapshotPin,
	"duplicate-effect",
	"freshness_busy",
	"freshness_outdated",
	"freshness_updated",
	"gitignored_state",
	"installed_agent_not_selected",
	"package_cleanup_failed",
	"retired_skill_copy_removed",
	"schema_upgrade_pending",
	"schema_upgraded",
	"skill_layout",
	"tracked_shared_skill_retained",
	"transaction_rolled_back",
	"skill_path_unknown",
	"skill_stage_kept",
	"skill_stage_scan_failed",
	"instruction_migration_skipped",
	"lock_policy_conflict",
	"lossy",
	"no-version-control",
	CodeAgentPluginWarning,
	CodeArchiveCacheUnavailable,
	"restart_required",
	"review_mcp_inventory_unavailable",
	"shared_file_requires_commit",
	"shared_skills_disabled",
	"shared_skills_enabled",
	"stale_transaction_staging",
	"stage_tracked_realization",
	"tessl_not_installed",
	"uncovered-agent",
	"unsupported",
	"uninstall_retained_incompatible",
	"unsupported_git_exclusion_receipt_version",
}
