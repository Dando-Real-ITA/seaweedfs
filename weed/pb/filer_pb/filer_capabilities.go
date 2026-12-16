package filer_pb

// CapabilityAppendConditions is the capability a filer reports in
// GetFilerConfigurationResponse.capabilities when AppendToEntry checks
// must_exist and expected_inode and says so in conditions_checked. An older
// filer omits it, and creates the entry an append names.
const CapabilityAppendConditions = "append-conditions"

// CapabilityRenameNoReplace is the capability a filer reports in
// GetFilerConfigurationResponse.capabilities when StreamRenameEntry checks
// fail_if_target_exists and says so in fail_if_target_exists_checked. An older
// filer omits it, and replaces the target.
const CapabilityRenameNoReplace = "rename-noreplace"

// CapabilityStrictMetadataHistoryGaps is reported by filers that honor
// SubscribeMetadataRequest.require_complete_history and fail if a bounded
// metadata subscription would skip a detected, unproven log gap. It does not
// guarantee that metadata logs were never purged outside the tracked gaps.
const CapabilityStrictMetadataHistoryGaps = "strict-metadata-history-gaps"
