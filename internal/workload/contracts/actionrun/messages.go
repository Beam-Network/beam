package actionrun

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
)

var (
	launchErrorCodes = []string{"invalid_request", "permission_denied", "admission_refused", "insufficient_credits",
		"action_not_found", "no_capable_orchestrator", "secrets_not_supported", "idempotency_conflict",
		"group_size_out_of_bounds", "resources_out_of_bounds", "exchange_limits_out_of_bounds",
		"deadline_out_of_bounds", "member_loss_policy_unsupported", "member_loss_policy_reserved", "runtime_unsupported"}
	lookupErrorCodes        = []string{"invalid_request", "permission_denied", "run_not_found", "run_terminal"}
	offerRejectionReasons   = []string{"no_capacity", "policy_refused", "runtime_unsupported"}
	ackErrorCodes           = []string{"invalid_payload", "run_not_found", "offer_unknown", "offer_expired", "attempt_unknown", "attempt_terminal", "stale_sequence", "stale_epoch"}
	leaseRefusalReasons     = []string{"attempt_unknown", "attempt_terminal", "lease_expired"}
	startRefusalReasons     = []string{"invalid_payload", "attempt_unknown", "offer_expired", "worker_unavailable", "runtime_unsupported", "trust_level_refused", "secrets_not_supported", "policy_refused"}
	checkpointRefusals      = []string{"checkpoint_not_declared", "checkpoint_too_large", "transfer_unavailable"}
	checkpointFailures      = []string{"checkpoint_transfer_failed", "transfer_unavailable"}
	cancelReasons           = []string{"launcher_cancelled", "run_deadline_expired", "run_failed", "member_lost", "lease_expired", "placement_released", "attempt_unknown"}
	failureCauses           = []string{"member_lost", "peer_lost", "lease_expired", "provisioning_rejected", "artifact_digest_mismatch", "artifact_unavailable", "input_unavailable", "checkpoint_unavailable", "output_unavailable", "exchange_failed", "action_exit_nonzero", "sandbox_failed", "gpu_unavailable", "trust_level_refused", "secrets_not_supported", "run_deadline_expired", "launcher_cancelled", "cancel_forced", "internal_error"}
	hostRPCMethods          = []string{"logger.debug", "logger.info", "logger.warn", "logger.error", "state.get", "state.set", "state.patch", "secrets.get", "group.members", "group.wait", "exchange.send", "exchange.receive", "checkpoint.publish", "progress.report"}
	groupOnlyHostRPCMethods = map[string]bool{"group.members": true, "group.wait": true, "exchange.send": true, "exchange.receive": true}
	planeFeatures           = []string{"action.execute", "action.exchange", "gpu", "run.seat", "run.serve", "run.streams", FeatureRunRelay, FeatureRunSeatShared, FeatureRunServeHead, FeatureRunCircuitReverse, FeatureRunCircuitRelay, FeatureRunCircuitCross, FeatureRunSeatSpread, FeatureRunServeGrant, FeatureRunModelsGrant, FeatureRunSeatReserved}
	failureAllowedStatuses  = map[string]bool{"failed": true, "partial": true, "cancelled": true, "expired": true}
)

var (
	schemaVersion = literal(SchemaVersion)

	launchInput = union("distribution", map[any]node{
		"shared": object(
			req("name", actionName), req("path", workspace), req("distribution", literal("shared")),
			req("source", storageRef),
		),
		"per_rank": object(
			req("name", actionName), req("path", workspace), req("distribution", literal("per_rank")),
			req("sources", array(object(req("rank", rank), req("source", storageRef)), 1, 256)),
		),
	})

	launchSchema = object(
		req("type", literal("launch")), req("schema_version", schemaVersion),
		req("request_id", actionID),
		req("idempotency_key", str(1, 256, "")),
		req("action_package_name", packageName),
		opt("action_version", version),
		opt("action_dist_tag", distTag),
		req("shape", shape),
		req("group_size", groupSize),
		req("resources", resourceRequest),
		opt("member_loss_policy", memberLossPolicy),
		opt("input", inlineJSON),
		opt("config", inlineJSON),
		req("inputs", array(launchInput, 0, MaxInputs)),
		req("outputs", array(object(
			req("name", actionName), req("path", workspace), req("required", boolean),
			req("destination", storageRef), opt("ranks", ranks),
		), 0, MaxOutputs)),
		opt("checkpoint_destination", object(req("storage_ref", storageRef))),
		opt("exchange_limits", exchangeLimits),
		opt("deadline_at", timestamp),
		opt("max_attempts", maxAttempts),
		opt("minimum_trust_level", literal("external")),
	)

	launchAckSchema = union("accepted", map[any]node{
		true: object(
			req("type", literal("launch_ack")), req("schema_version", schemaVersion),
			req("request_id", actionID),
			req("idempotency_key", str(1, 256, "")),
			req("accepted", literal(true)),
			req("created", boolean),
			req("run_id", actionID),
			req("status", runStatus),
			req("action_package_name", packageName),
			req("action_version", version),
			req("artifact_sha256", sha256Hex),
			req("trust_level", trustLevel),
			req("credit_reservation", object(req("reservation_id", actionID), req("reserved_credits", credits))),
		),
		false: object(
			req("type", literal("launch_ack")), req("schema_version", schemaVersion),
			req("request_id", nullable(actionID)),
			req("idempotency_key", nullable(str(1, 256, ""))),
			req("accepted", literal(false)),
			req("error", coded(launchErrorCodes...)),
		),
	})

	runCancelSchema = object(
		req("type", literal("cancel")), req("schema_version", schemaVersion),
		req("request_id", actionID), req("run_id", actionID), req("reason", nullable(str(0, 512, ""))),
	)

	runCancelAckSchema = union("accepted", map[any]node{
		true: object(
			req("type", literal("cancel_ack")), req("schema_version", schemaVersion),
			req("request_id", actionID), req("run_id", actionID),
			req("accepted", literal(true)), req("status", runStatus),
		),
		false: object(
			req("type", literal("cancel_ack")), req("schema_version", schemaVersion),
			req("request_id", nullable(actionID)), req("run_id", nullable(actionID)),
			req("accepted", literal(false)), req("error", coded(lookupErrorCodes...)),
		),
	})

	statusSchema = object(
		req("type", literal("status")), req("schema_version", schemaVersion),
		req("request_id", actionID), req("run_id", actionID),
	)

	runProjection = object(
		req("run_id", actionID),
		req("status", runStatus),
		req("shape", shape),
		req("group_size", groupSize),
		req("membership_epoch", nonNegativeInt),
		req("member_loss_policy", memberLossPolicy),
		req("action_package_name", packageName),
		req("action_version", version),
		req("artifact_sha256", sha256Hex),
		req("trust_level", trustLevel),
		req("created_at", timestamp),
		req("updated_at", timestamp),
		req("deadline_at", nullable(timestamp)),
		req("failure", nullable(failure)),
		req("members", array(object(
			req("rank", rank),
			req("execution_id", actionID),
			req("attempt", nullable(attemptNumber)),
			req("attempt_id", nullable(actionID)),
			req("attempt_status", nullable(attemptStatus)),
			req("hotkey", nullable(hotkey)),
			req("worker_id", nullable(workerID)),
			req("lease_expires_at", nullable(timestamp)),
		), 1, 256)),
		req("latest_checkpoint", nullable(object(
			req("checkpoint_id", actionID), req("rank", rank), req("step", nonNegativeInt), req("durable_at", timestamp),
		))),
		req("outputs", array(object(
			req("name", actionName), req("rank", rank),
			req("status", enum("pending", "transferring", "ready", "failed")),
			req("transfer_id", nullable(actionID)),
		), 0, MaxStatusOutputs)),
		req("usage", nullable(usage)),
	)

	statusReplySchema = union("accepted", map[any]node{
		true: object(
			req("type", literal("status_reply")), req("schema_version", schemaVersion),
			req("request_id", actionID), req("accepted", literal(true)), req("run", runProjection),
		),
		false: object(
			req("type", literal("status_reply")), req("schema_version", schemaVersion),
			req("request_id", nullable(actionID)), req("run_id", nullable(actionID)),
			req("accepted", literal(false)), req("error", coded(lookupErrorCodes...)),
		),
	})

	eventsSchema = union("kind", map[any]node{
		"placed": event("placed", object(
			req("hotkey", hotkey),
			req("members", array(object(req("rank", rank), req("attempt_id", actionID), req("worker_id", workerID)), 1, 256)),
		)),
		"member_running": event("member_running", object(
			req("rank", rank), req("attempt", attemptNumber), req("attempt_id", actionID),
		)),
		"membership_changed": event("membership_changed", object(
			req("membership_epoch", membershipEpoch), req("ranks", array(rank, 0, 256)), req("lost_ranks", array(rank, 0, 256)),
		)),
		"progress": event("progress", object(
			req("rank", rank), req("phase", progressPhase), req("step", nullable(nonNegativeInt)), req("metrics", metrics),
		)),
		"checkpoint_durable": event("checkpoint_durable", object(
			req("checkpoint_id", actionID), req("rank", rank), req("step", nonNegativeInt),
		)),
		"output_ready": event("output_ready", object(
			req("name", actionName), req("rank", rank), req("transfer_id", actionID),
		)),
		"terminal": event("terminal", object(
			req("status", enum("completed", "partial", "failed", "cancelled", "expired")),
			req("failure", nullable(failure)),
			req("usage", usage),
			req("charged_credits", credits),
		)),
	})
)

func event(kind string, details node) node {
	return object(
		req("type", literal("events")), req("schema_version", schemaVersion),
		req("run_id", actionID), req("event_id", actionID), req("sequence", positiveInt),
		req("occurred_at", timestamp), req("kind", literal(kind)), req("details", details),
	)
}

func message(messageType string, fields ...field) node {
	return object(append([]field{
		req("type", literal(messageType)), req("schema_version", schemaVersion), req("message_id", actionID),
	}, fields...)...)
}

func ack(messageType string, echo []field, body ...field) node {
	fields := []field{
		req("type", literal(messageType)), req("schema_version", schemaVersion),
		req("acked_message_id", nullable(actionID)),
		req("accepted", boolean),
		req("error", nullable(coded(ackErrorCodes...))),
	}
	for _, f := range echo {
		fields = append(fields, req(f.name, nullable(f.check)))
	}
	return object(append(fields, body...)...)
}

func echo(fields ...field) []field { return fields }

var (
	workerLocality = str(1, 64, `^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

	reservationName = str(1, 32, `^[a-z][a-z0-9-]{0,31}$`)

	capabilitySchema = message("action_capability",
		req("sequence", positiveInt),
		req("reported_at", timestamp),
		req("runtimes", array(runtime, 1, 2)),
		req("features", array(enum(planeFeatures...), 1, len(planeFeatures))),
		req("accepted_trust_levels", array(trustLevel, 1, 3)),
		req("max_concurrent_actions", positiveInt),
		req("workers", array(object(
			req("worker_id", workerID),
			req("features", array(enum(WorkerFeatures...), 1, len(WorkerFeatures))),
			req("runtimes", array(runtime, 1, 2)),
			opt("cpu_millis", positiveInt),
			opt("memory_bytes", positiveInt),
			opt("scratch_bytes", positiveInt),
			opt("gpu", gpuCapability),

			opt("lane_seats", literal(true)),
			opt("site", workerLocality),
			opt("region", workerLocality),

			opt("reachability", enum(ReachabilityClasses...)),
		), 0, MaxCapabilityWorkers)),

		opt("capacity", capacitySummary),
	)

	capacityShare = func(min, max float64) node {
		return float(min, func(value float64) string {
			if value > max {
				return fmt.Sprintf("%v is above %v", value, max)
			}
			return ""
		})
	}
	capacityHistogram = func(buckets []int64) node {
		counts := array(nonNegativeInt, len(buckets), len(buckets))
		return func(c *checker, path string, value any) {
			before := len(c.issues)
			counts(c, path, value)
			if len(c.issues) > before {
				return
			}
			list := value.([]any)
			for index := 1; index < len(list); index++ {
				if list[index].(int64) > list[index-1].(int64) {
					c.fail(InvalidValue, path, "a cumulative histogram never grows from one bucket to the next")
					return
				}
			}
		}
	}
	capacityTotal   = object(req("declared", nonNegativeInt), req("budget", nonNegativeInt), req("free", nonNegativeInt))
	capacitySummary = object(
		req("workers", object(req("available", nonNegativeInt), req("idle", nonNegativeInt))),
		req("features", array(enum(WorkerFeatures...), 0, len(WorkerFeatures))),
		req("runtimes", array(runtime, 0, 2)),
		req("ceiling", object(
			req("memory", capacityShare(MinCapacityCeiling, MaxCapacityCeiling)),
			req("vram", capacityShare(MinCapacityCeiling, MaxCapacityCeiling)),
			req("scratch", capacityShare(MinCapacityCeiling, MaxCapacityCeiling)),
			req("cpu", capacityShare(MinCapacityCeiling, MaxCapacityCPUCeiling)),
		)),
		req("totals", object(
			req("cpu_millis", capacityTotal), req("memory_bytes", capacityTotal), req("scratch_bytes", capacityTotal),
			req("vram_bytes", capacityTotal), req("gpus", capacityTotal),
		)),
		req("histogram", object(
			req("memory_bytes", capacityHistogram(CapacityByteBuckets)),
			req("vram_bytes", capacityHistogram(CapacityByteBuckets)),
			req("cpu_millis", capacityHistogram(CapacityCPUBuckets)),
			req("memory_bytes_idle", capacityHistogram(CapacityByteBuckets)),
			req("vram_bytes_idle", capacityHistogram(CapacityByteBuckets)),
			req("cpu_millis_idle", capacityHistogram(CapacityCPUBuckets)),
			req("gpus", array(object(
				req("model", ascii(1, 128)), req("vram_bytes", positiveInt), req("workers", capacityHistogram(CapacityGPUBuckets)),
			), 0, MaxCapacityGPUModels)),
		)),
		req("rooms", array(capacityRoom(), 0, MaxCapacityRooms)),

		opt("gpu_rooms", array(capacityRoom(), 0, MaxCapacityGPURooms)),

		opt("reserved_rooms", array(capacityRoom(req("reservation", reservationName)), 0, MaxCapacityReservedRooms)),
		opt("health", object(
			req("min", capacityShare(MinCapacityHealth, 1)), req("mean", capacityShare(MinCapacityHealth, 1)),
		)),

		opt("reachability", object(
			req("direct", nonNegativeInt), req("punchable", nonNegativeInt), req("relay_only", nonNegativeInt),
		)),
	)

	provisionedSchema = message("action_provisioned",
		req("run_id", actionID), req("offer_id", actionID), req("provisioned_at", timestamp),
		req("members", array(object(
			req("rank", rank), req("execution_id", actionID), req("attempt_id", actionID), req("worker_id", workerID),
		), 1, 256)),
	)

	offerRejectedSchema = message("action_offer_rejected",
		req("run_id", actionID), req("offer_id", actionID),
		req("attempt_ids", array(actionID, 1, 256)),
		req("reason", enum(offerRejectionReasons...)),
		req("detail", detail),
	)

	heartbeatSchema = message("action_heartbeat",
		req("sent_at", timestamp),
		req("attempts", array(object(
			req("run_id", actionID), req("attempt_id", actionID), req("worker_id", workerID),
			req("status", enum("provisioning", "acknowledged", "running")),
			opt("worker_seen_at", timestamp),
		), 1, MaxHeartbeatAttempts)),
	)

	progressSchema = message("action_progress",
		req("run_id", actionID), req("attempt_id", actionID), req("rank", rank),
		req("sequence", positiveInt), req("reported_at", timestamp),
		req("status", enum("acknowledged", "running")),
		req("phase", progressPhase),
		req("step", nullable(nonNegativeInt)),
		req("metrics", metrics),
		req("checkpoint_request", nullable(object(
			req("checkpoint_id", actionID), req("step", nonNegativeInt), req("path", workspace),
			req("size_bytes", positiveInt), req("sha256", sha256Hex),
		))),
	)

	resultSchema = message("action_result",
		req("run_id", actionID), req("execution_id", actionID), req("attempt_id", actionID),
		req("rank", rank), req("worker_id", workerID),
		req("status", enum("completed", "failed", "cancelled")),
		req("finished_at", timestamp),
		req("exit_code", nullable(integer(-255, 255))),
		req("failure", nullable(object(
			req("code", enum(failureCauses...)), req("detail", detail), req("retryable", boolean),
		))),
		req("outputs", array(object(
			req("name", actionName), req("path", workspace), req("size_bytes", nonNegativeInt), req("sha256", sha256Hex),
		), 0, 256)),
		req("log_tail", nullable(str(0, 65_536, ""))),
		req("usage", usage),
	)

	reconcileReportSchema = message("action_reconcile_report",
		req("reconcile_message_id", actionID),
		req("reported_at", timestamp),
		req("page", positiveInt),
		req("last_page", boolean),
		req("attempts", array(object(
			req("run_id", actionID), req("attempt_id", actionID), req("rank", rank),
			req("worker_id", nullable(workerID)),
			req("status", enum("offered", "provisioning", "acknowledged", "running", "completed", "failed", "cancelled")),
		), 0, MaxReconcilePageAttempts)),
	)

	startAckSchema = ack("action_start_ack", echo(req("run_id", actionID)),
		req("attempts", array(union("dispatched", map[any]node{
			true: object(req("attempt_id", actionID), req("dispatched", literal(true))),
			false: object(req("attempt_id", actionID), req("dispatched", literal(false)),
				req("reason", enum(startRefusalReasons...)), req("detail", detail)),
		}), 0, 256)),
	)

	membershipAckSchema = ack("action_membership_ack",
		echo(req("run_id", actionID), req("membership_epoch", membershipEpoch)),
		req("delivered_attempt_ids", array(actionID, 0, 256)),
	)

	cancelAckSchema = ack("action_cancel_ack", echo(req("run_id", actionID)),
		req("attempts", array(object(
			req("attempt_id", actionID), req("outcome", enum("stopping", "not_found", "already_terminal")),
		), 0, 256)),
	)

	checkpointAckSchema = ack("action_checkpoint_ack",
		echo(req("run_id", actionID), req("attempt_id", actionID), req("checkpoint_id", actionID)))

	offerSchema = message("action_offer",
		req("run_id", actionID), req("offer_id", actionID),
		req("shape", shape), req("group_size", groupSize), req("placement", placement),
		req("runtime", runtime), req("trust_level", trustLevel),
		req("action_package_name", packageName), req("action_version", version),
		req("artifact_sha256", sha256Hex),
		req("resources", resourceRequest),
		req("offer_expires_at", timestamp),
		req("executions", array(object(
			req("rank", rank), req("execution_id", actionID), req("attempt_id", actionID), req("attempt", attemptNumber),
		), 1, 256)),
	)

	startShared = object(
		req("action_package_name", packageName),
		req("action_version", version),

		opt("entrypoint", ascii(1, 512)),
		req("artifact_sha256", sha256Hex),
		req("timeout_seconds", positiveInt),
		opt("input", inlineJSON),
		opt("config", inlineJSON),
		req("registry_artifact", object(
			req("url", str(0, 4096, `^[\x20-\x7e]*$`, httpsURL)),
			opt("headers", record(recordKey(1, 64), ascii(0, 1024), 8)),
			opt("media_type", ascii(1, 128)),
			opt("size_bytes", positiveInt),
			opt("publisher_public_key", ascii(1, 1024)),
			opt("publisher_signature", ascii(1, 4096)),
		)),

		opt("secret_broker", func(c *checker, path string, _ any) {
			c.fail(SecretsNotSupported, path, "secrets are refused on external placement in v1")
		}),
		req("sandbox", object(
			req("runtime", runtime),
			opt("oci_image", ascii(0, 1024)),
			opt("command", array(str(0, -1, ""), 0, 256)),
			opt("fuel", positiveInt),
		)),
		opt("host_rpc_methods", array(enum(hostRPCMethods...), 0, len(hostRPCMethods))),
		req("shape", shape),
		req("group_size", groupSize),
		req("attempt", attemptNumber),
		req("placement", placement),
		req("trust_level", trustLevel),
		req("resources", resourceGrant),
		req("inputs", array(union("distribution", map[any]node{
			"shared": object(
				req("name", actionName), req("path", workspace), req("distribution", literal("shared")),
				req("transfer_id", actionID), opt("size_bytes", nonNegativeInt), opt("sha256", sha256Hex),
			),
			"per_rank": object(
				req("name", actionName), req("path", workspace), req("distribution", literal("per_rank")),
			),
		}), 0, MaxInputs)),
		req("outputs", array(object(
			req("name", actionName), req("path", workspace), req("required", boolean),
			opt("max_bytes", positiveInt), opt("ranks", ranks),
		), 0, MaxOutputs)),
		opt("exchange", object(
			req("session_id", actionID), req("limits", exchangeLimits), req("expires_at", timestamp),
		)),
		opt("checkpoint_destination", object(req("max_checkpoint_bytes", positiveInt))),
		opt("resume_from", object(
			req("checkpoint_id", actionID), req("step", nonNegativeInt), req("path", workspace), req("transfer_id", actionID),
		)),
		req("member_loss_policy", memberLossPolicy),
		req("retry_policy", object(
			req("retry", enum("none", "safe")), req("resume", enum("none", "checkpoint")), req("max_attempts", maxAttempts),
		)),
	)

	startSchema = message("action_start",
		req("run_id", actionID), req("offer_id", actionID),
		req("shared", startShared),
		req("executions", array(object(
			req("rank", rank), req("execution_id", actionID), req("task_id", actionID),
			req("lease_expires_at", timestamp),
			req("inputs", array(object(
				req("name", actionName), req("transfer_id", actionID),
				opt("size_bytes", nonNegativeInt), opt("sha256", sha256Hex),
			), 0, MaxPerRankInputs)),
		), 1, 256)),
	)

	membershipSchema = message("action_membership",
		req("run_id", actionID), req("exchange_session_id", actionID),
		req("membership_epoch", membershipEpoch), req("issued_at", timestamp),
		req("members", array(object(req("rank", rank), req("attempt_id", actionID), req("worker_id", workerID)), 1, 256)),
		req("lost", array(object(req("rank", rank), req("attempt_id", actionID), req("reason", enum(failureCauses...))), 0, 256)),
	)

	cancelSchema = message("action_cancel",
		req("run_id", actionID),
		req("attempt_ids", array(actionID, 1, 256)),
		req("reason", enum(cancelReasons...)),
		req("grace_seconds", integer(0, MaxCancelGraceSeconds)),
	)

	reconcileSchema = message("action_reconcile",
		req("requested_at", timestamp),
		req("reason", enum("runtime_restart", "session_reconnect", "periodic")),
	)

	checkpointSchema = union("outcome", map[any]node{
		"durable": message("action_checkpoint",
			req("run_id", actionID), req("attempt_id", actionID), req("checkpoint_id", actionID),
			req("step", nonNegativeInt), req("outcome", literal("durable")), req("durable_at", timestamp),
		),
		"failed": message("action_checkpoint",
			req("run_id", actionID), req("attempt_id", actionID), req("checkpoint_id", actionID),
			req("step", nonNegativeInt), req("outcome", literal("failed")),
			req("reason", enum(checkpointFailures...)), req("detail", detail),
		),
	})

	capabilityAckSchema      = ack("action_capability_ack", echo(req("sequence", positiveInt)))
	provisionedAckSchema     = ack("action_provisioned_ack", echo(req("run_id", actionID), req("offer_id", actionID)))
	offerRejectedAckSchema   = ack("action_offer_rejected_ack", echo(req("run_id", actionID), req("offer_id", actionID)))
	reconcileReportAckSchema = ack("action_reconcile_report_ack", echo(req("page", positiveInt)))

	resultAckSchema = ack("action_result_ack", echo(req("run_id", actionID), req("attempt_id", actionID)),
		req("workspace", nullable(union("action", map[any]node{
			"release": object(req("action", literal("release"))),
			"retain":  object(req("action", literal("retain")), req("retain_until", timestamp)),
		}))),
	)

	heartbeatAckSchema = ack("action_heartbeat_ack", nil,
		req("leases", array(union("renewed", map[any]node{
			true:  object(req("attempt_id", actionID), req("renewed", literal(true)), req("lease_expires_at", timestamp)),
			false: object(req("attempt_id", actionID), req("renewed", literal(false)), req("reason", enum(leaseRefusalReasons...))),
		}), 0, MaxHeartbeatAttempts)),
	)

	progressAckSchema = ack("action_progress_ack",
		echo(req("run_id", actionID), req("attempt_id", actionID), req("sequence", positiveInt)),
		req("checkpoint", nullable(union("accepted", map[any]node{
			true:  object(req("checkpoint_id", actionID), req("accepted", literal(true)), req("transfer_id", actionID)),
			false: object(req("checkpoint_id", actionID), req("accepted", literal(false)), req("reason", enum(checkpointRefusals...))),
		}))),
	)
)

type rule func(c *checker, payload map[string]any, value any)

type messageSpec struct {
	schema   node
	newValue func() any
	rules    []rule
}

var messageSpecs = map[string]messageSpec{
	"launch":       {launchSchema, func() any { return &Launch{} }, []rule{launchRules}},
	"launch_ack":   {launchAckSchema, func() any { return &LaunchAck{} }, nil},
	"cancel":       {runCancelSchema, func() any { return &RunCancel{} }, nil},
	"cancel_ack":   {runCancelAckSchema, func() any { return &RunCancelAck{} }, nil},
	"status":       {statusSchema, func() any { return &Status{} }, nil},
	"status_reply": {statusReplySchema, func() any { return &StatusReply{} }, []rule{statusReplyRules}},
	"events":       {eventsSchema, func() any { return &RunEvent{} }, []rule{eventRules}},

	"action_capability":           {capabilitySchema, func() any { return &ActionCapability{} }, []rule{capabilityRules}},
	"action_capability_ack":       {capabilityAckSchema, func() any { return &ActionCapabilityAck{} }, []rule{ackRule([]string{"sequence"}, nil, nil)}},
	"action_offer":                {offerSchema, func() any { return &ActionOffer{} }, []rule{offerRules}},
	"action_provisioned":          {provisionedSchema, func() any { return &ActionProvisioned{} }, []rule{provisionedRules}},
	"action_provisioned_ack":      {provisionedAckSchema, func() any { return &ActionProvisionedAck{} }, []rule{ackRule([]string{"run_id", "offer_id"}, nil, nil)}},
	"action_offer_rejected":       {offerRejectedSchema, func() any { return &ActionOfferRejected{} }, []rule{offerRejectedRules}},
	"action_offer_rejected_ack":   {offerRejectedAckSchema, func() any { return &ActionOfferRejectedAck{} }, []rule{ackRule([]string{"run_id", "offer_id"}, nil, nil)}},
	"action_start":                {startSchema, func() any { return &ActionStart{} }, []rule{startRules}},
	"action_start_ack":            {startAckSchema, func() any { return &ActionStartAck{} }, []rule{ackRule([]string{"run_id"}, []string{"attempts"}, []string{"attempts"}), startAckRules}},
	"action_heartbeat":            {heartbeatSchema, func() any { return &ActionHeartbeat{} }, []rule{heartbeatRules}},
	"action_heartbeat_ack":        {heartbeatAckSchema, func() any { return &ActionHeartbeatAck{} }, []rule{ackRule(nil, []string{"leases"}, []string{"leases"})}},
	"action_progress":             {progressSchema, func() any { return &ActionProgress{} }, nil},
	"action_progress_ack":         {progressAckSchema, func() any { return &ActionProgressAck{} }, []rule{ackRule([]string{"run_id", "attempt_id", "sequence"}, []string{"checkpoint"}, nil)}},
	"action_membership":           {membershipSchema, func() any { return &ActionMembership{} }, []rule{membershipRules}},
	"action_membership_ack":       {membershipAckSchema, func() any { return &ActionMembershipAck{} }, []rule{ackRule([]string{"run_id", "membership_epoch"}, []string{"delivered_attempt_ids"}, nil)}},
	"action_result":               {resultSchema, func() any { return &ActionResult{} }, []rule{resultRules}},
	"action_result_ack":           {resultAckSchema, func() any { return &ActionResultAck{} }, []rule{ackRule([]string{"run_id", "attempt_id"}, []string{"workspace"}, []string{"workspace"})}},
	"action_cancel":               {cancelSchema, func() any { return &ActionCancel{} }, []rule{cancelRules}},
	"action_cancel_ack":           {cancelAckSchema, func() any { return &ActionCancelAck{} }, []rule{ackRule([]string{"run_id"}, []string{"attempts"}, []string{"attempts"}), cancelAckRules}},
	"action_reconcile":            {reconcileSchema, func() any { return &ActionReconcile{} }, nil},
	"action_reconcile_report":     {reconcileReportSchema, func() any { return &ActionReconcileReport{} }, []rule{reconcileReportRules}},
	"action_reconcile_report_ack": {reconcileReportAckSchema, func() any { return &ActionReconcileReportAck{} }, []rule{ackRule([]string{"page"}, nil, nil)}},
	"action_checkpoint":           {checkpointSchema, func() any { return &ActionCheckpoint{} }, nil},
	"action_checkpoint_ack":       {checkpointAckSchema, func() any { return &ActionCheckpointAck{} }, []rule{ackRule([]string{"run_id", "attempt_id", "checkpoint_id"}, nil, nil)}},
}

func unique[T comparable](c *checker, values []T, path, what string) {
	seen := make(map[T]bool, len(values))
	for _, value := range values {
		if seen[value] {
			c.fail(InvalidValue, path, what+" must be unique")
			return
		}
		seen[value] = true
	}
}

func checkShapeSize(c *checker, shape string, groupSize int64, path string) {
	if (shape == "single" && groupSize != 1) || (shape != "single" && groupSize < 2) {
		c.fail(InvalidValue, path, fmt.Sprintf("group_size %d does not fit shape %s", groupSize, shape))
	}
}

func checkMemberLossPolicy(c *checker, policy, path string) {
	if policy == "replace" {
		c.fail(MemberLossPolicyReserved, path, "the replace member-loss policy is reserved until phase 4")
	}
}

func checkCompleteRanks(c *checker, ranks []int64, groupSize int64, path string) {
	seen := map[int64]bool{}
	ok := int64(len(ranks)) == groupSize
	for _, value := range ranks {
		ok = ok && !seen[value] && value < groupSize
		seen[value] = true
	}
	if !ok {
		c.fail(InvalidValue, path, fmt.Sprintf("ranks must be exactly 0..%d, each once", groupSize-1))
	}
}

func checkRanksForShape(c *checker, shape string, ranks []int64, groupSize int64, path string) {
	if shape != "fan_out" {
		checkCompleteRanks(c, ranks, groupSize, path)
		return
	}
	seen := map[int64]bool{}
	ok := len(ranks) > 0
	for _, value := range ranks {
		ok = ok && !seen[value] && value < groupSize
		seen[value] = true
	}
	if !ok {
		c.fail(InvalidValue, path, fmt.Sprintf("fan_out ranks must be a non-empty set of distinct ranks below %d", groupSize))
	}
}

func checkFailureForStatus(c *checker, status string, hasFailure bool, path string) {
	if status == "failed" && !hasFailure {
		c.fail(InvalidValue, path, "a failed status names its failure")
	}
	if !failureAllowedStatuses[status] && hasFailure {
		c.fail(InvalidValue, path, "status "+status+" carries no failure")
	}
}

func checkExchangeLimits(c *checker, limits ExchangeLimits, path string) {
	if limits.MaxFileBytes > limits.TotalBytesBudget {
		c.fail(InvalidValue, at(path, "max_file_bytes"), "max_file_bytes exceeds total_bytes_budget")
	}
	if limits.MaxFileBytes > limits.InboxMaxBytes {
		c.fail(InvalidValue, at(path, "max_file_bytes"), "max_file_bytes exceeds inbox_max_bytes")
	}
}

func checkOutputRanks(c *checker, outputRanks []int64, groupSize int64, path string) {
	unique(c, outputRanks, path, "output ranks")
	for _, value := range outputRanks {
		if value >= groupSize {
			c.fail(InvalidValue, path, "output ranks are below group_size")
			return
		}
	}
}

func launchRules(c *checker, _ map[string]any, value any) {
	launch := value.(*Launch)
	if (launch.ActionVersion == "") == (launch.ActionDistTag == "") {
		c.fail(InvalidValue, "action_version", "exactly one of action_version and action_dist_tag")
	}
	checkShapeSize(c, launch.Shape, launch.GroupSize, "group_size")
	checkMemberLossPolicy(c, launch.MemberLossPolicy, "member_loss_policy")
	if launch.Shape == "single" && launch.MemberLossPolicy != "" && launch.MemberLossPolicy != "fail" {
		c.fail(InvalidValue, "member_loss_policy", "a single run only fails when its member is lost")
	}
	if launch.Shape != "group" && launch.ExchangeLimits != nil {
		c.fail(InvalidValue, "exchange_limits", "exchange limits apply to group runs only")
	}
	if launch.ExchangeLimits != nil {
		checkExchangeLimits(c, *launch.ExchangeLimits, "exchange_limits")
	}
	var names, paths []string
	perRank := 0
	for index, input := range launch.Inputs {
		if input.Distribution == "per_rank" {
			perRank++
			sourceRanks := make([]int64, 0, len(input.Sources))
			for _, source := range input.Sources {
				sourceRanks = append(sourceRanks, source.Rank)
			}
			checkCompleteRanks(c, sourceRanks, launch.GroupSize, at(atIndex("inputs", index), "sources"))
		}
		names = append(names, input.Name)
		paths = append(paths, input.Path)
	}
	unique(c, names, "inputs", "input names")
	outputNames := []string{}
	statusOutputs := int64(0)
	for index, output := range launch.Outputs {
		outputNames = append(outputNames, output.Name)
		paths = append(paths, output.Path)
		if output.Ranks != nil {
			checkOutputRanks(c, output.Ranks, launch.GroupSize, at(atIndex("outputs", index), "ranks"))
			statusOutputs += int64(len(output.Ranks))
		} else {
			statusOutputs += launch.GroupSize
		}
	}
	unique(c, outputNames, "outputs", "output names")
	unique(c, paths, "inputs", "workspace paths")
	if perRank > MaxPerRankInputs {
		c.fail(InvalidValue, "inputs", fmt.Sprintf("at most %d per-rank inputs", MaxPerRankInputs))
	}
	if statusOutputs > MaxStatusOutputs {
		c.fail(InvalidValue, "outputs", fmt.Sprintf("outputs × producing ranks is limited to %d per run", MaxStatusOutputs))
	}
}

func statusReplyRules(c *checker, _ map[string]any, value any) {
	run := value.(*StatusReply).Run
	if run == nil {
		return
	}
	memberRanks := make([]int64, 0, len(run.Members))
	for index, member := range run.Members {
		memberRanks = append(memberRanks, member.Rank)
		set := 0
		if member.Attempt != nil {
			set++
		}
		if member.AttemptID != nil {
			set++
		}
		if member.AttemptStatus != nil {
			set++
		}
		path := atIndex("run.members", index)
		if set != 0 && set != 3 {
			c.fail(InvalidValue, at(path, "attempt_id"), "attempt, attempt_id and attempt_status are all null or all set")
		}
		if set == 0 && (member.LeaseExpiresAt != nil || member.WorkerID != nil || member.Hotkey != nil) {
			c.fail(InvalidValue, at(path, "lease_expires_at"), "a member without an attempt has no placement or lease")
		}
	}
	checkShapeSize(c, run.Shape, run.GroupSize, "run.group_size")
	checkCompleteRanks(c, memberRanks, run.GroupSize, "run.members")
	checkFailureForStatus(c, run.Status, run.Failure != nil, "run.failure")
}

func eventRules(c *checker, _ map[string]any, value any) {
	switch details := value.(*RunEvent).Details.(type) {
	case *EventTerminal:
		checkFailureForStatus(c, details.Status, details.Failure != nil, "details.failure")
	case *EventMembershipChanged:
		unique(c, append(append([]int64{}, details.Ranks...), details.LostRanks...), "details.ranks", "ranks")
	case *EventPlaced:
		memberRanks := []int64{}
		for _, member := range details.Members {
			memberRanks = append(memberRanks, member.Rank)
		}
		unique(c, memberRanks, "details.members", "ranks")
	}
}

func capabilityRules(c *checker, _ map[string]any, value any) {
	capability := value.(*ActionCapability)
	unique(c, capability.Runtimes, "runtimes", "runtimes")
	unique(c, capability.Features, "features", "features")
	unique(c, capability.AcceptedTrustLevels, "accepted_trust_levels", "trust levels")
	workerIDs := []string{}
	for _, worker := range capability.Workers {
		workerIDs = append(workerIDs, worker.WorkerID)
	}
	unique(c, workerIDs, "workers", "worker ids")

	if slices.ContainsFunc(capability.Workers, func(worker WorkerCapability) bool { return worker.Reachability != "" }) {
		for index, worker := range capability.Workers {
			if worker.Reachability == "" {
				c.fail(InvalidValue, at(atIndex("workers", index), "reachability"), "an orchestrator reporting classes reports every Worker's")
			}
		}
	}
	if !contains(capability.Features, "action.execute") && !contains(capability.Features, "run.seat") {
		c.fail(InvalidValue, "features", "an action capability advertises action.execute or run.seat")
	}
	for _, feature := range []string{WorkerFeatureRunServe, WorkerFeatureRunStreams, FeatureRunSeatShared, FeatureRunSeatSpread, FeatureRunModelsGrant} {
		if contains(capability.Features, feature) && !contains(capability.Features, WorkerFeatureRunSeat) {
			c.fail(InvalidValue, "features", feature+" comes with run.seat")
		}
	}
	if contains(capability.Features, FeatureRunServeHead) &&
		(!contains(capability.Features, WorkerFeatureRunServe) || !contains(capability.Features, WorkerFeatureRunStreams)) {
		c.fail(InvalidValue, "features", FeatureRunServeHead+" comes with run.serve and run.streams")
	}
	if contains(capability.Features, FeatureRunServeGrant) && !contains(capability.Features, WorkerFeatureRunServe) {
		c.fail(InvalidValue, "features", FeatureRunServeGrant+" comes with run.serve")
	}
	if contains(capability.Features, FeatureRunSeatReserved) && !contains(capability.Features, FeatureRunSeatShared) {
		c.fail(InvalidValue, "features", FeatureRunSeatReserved+" comes with run.seat.shared")
	}
	for _, feature := range []string{FeatureRunCircuitReverse, FeatureRunCircuitRelay} {
		if contains(capability.Features, feature) && !contains(capability.Features, WorkerFeatureRunStreams) {
			c.fail(InvalidValue, "features", feature+" comes with run.streams")
		}
	}
	if contains(capability.Features, FeatureRunCircuitCross) && !contains(capability.Features, FeatureRunCircuitReverse) {
		c.fail(InvalidValue, "features", FeatureRunCircuitCross+" comes with run.circuit.reverse")
	}
	if (capability.Capacity != nil) != contains(capability.Features, FeatureRunSeatShared) {
		c.fail(InvalidValue, "capacity", "a capacity summary comes with run.seat.shared, and run.seat.shared with one")
	}
	if capability.Capacity != nil {
		capacityRules(c, capability)
	}
	for index, worker := range capability.Workers {
		path := atIndex("workers", index)
		unique(c, worker.Features, at(path, "features"), "features")
		for _, feature := range worker.Features {
			if !contains(capability.Features, feature) {
				c.fail(InvalidValue, at(path, "features"), "a Worker feature the orchestrator does not advertise")
				break
			}
		}
		for _, feature := range []string{WorkerFeatureRunServe, WorkerFeatureRunStreams, WorkerFeatureRunModelsGrant} {
			if contains(worker.Features, feature) && !contains(worker.Features, WorkerFeatureRunSeat) {
				c.fail(InvalidValue, at(path, "features"), feature+" comes with run.seat")
			}
		}
		workerHeadRule(c, worker.Features, at(path, "features"))
		if contains(worker.Features, WorkerFeatureRunServeGrant) && !contains(worker.Features, WorkerFeatureRunServe) {
			c.fail(InvalidValue, at(path, "features"), WorkerFeatureRunServeGrant+" comes with run.serve")
		}
		unique(c, worker.Runtimes, at(path, "runtimes"), "runtimes")
		for _, workerRuntime := range worker.Runtimes {
			if !contains(capability.Runtimes, workerRuntime) {
				c.fail(InvalidValue, at(path, "runtimes"), "a Worker runtime the orchestrator does not advertise")
				break
			}
		}
		if worker.GPU != nil && !contains(capability.Features, "gpu") {
			c.fail(InvalidValue, at(path, "gpu"), "a GPU Worker needs the gpu feature")
		}
		if worker.LaneSeats && !contains(worker.Features, WorkerFeatureRunStreams) {
			c.fail(InvalidValue, at(path, "lane_seats"), "a Worker holding lane seats lists run.streams")
		}
	}
}

func capacityReachabilityRules(c *checker, capacity *CapacitySummary) {
	counts := capacity.Reachability
	if counts == nil {
		for _, room := range slices.Concat(capacity.Rooms, capacity.GPURooms, capacity.ReservedRooms) {
			if room.Reachability != "" {
				c.fail(InvalidValue, "capacity.reachability", "rooms carry a reachability class only with the summary's counts")
				return
			}
		}
		return
	}
	if counts.Direct+counts.Punchable+counts.RelayOnly != capacity.Workers.Available {
		c.fail(InvalidValue, "capacity.reachability", "the reachability counts sum to the available Workers")
	}
	rooms := map[string]int64{}
	for _, list := range []struct {
		path  string
		rooms []CapacityRoom
	}{{"capacity.rooms", capacity.Rooms}, {"capacity.gpu_rooms", capacity.GPURooms}} {
		for index, room := range list.rooms {
			if room.Reachability == "" {
				c.fail(InvalidValue, at(atIndex(list.path, index), "reachability"), "with the summary's reachability counts, every room carries its class")
			}
			rooms[room.Reachability]++
		}
	}
	for _, class := range ReachabilityClasses {
		if rooms[class] > counts.Count(class) {
			c.fail(InvalidValue, "capacity.reachability."+class, "a class counts at least its rooms")
		}
	}
	for index, room := range capacity.ReservedRooms {
		if room.Reachability == "" {
			c.fail(InvalidValue, at(atIndex("capacity.reserved_rooms", index), "reachability"),
				"with the summary's reachability counts, every reserved room carries its class")
		}
	}
}

func capacityRules(c *checker, capability *ActionCapability) {
	capacity := capability.Capacity
	unique(c, capacity.Features, "capacity.features", "features")
	workerHeadRule(c, capacity.Features, "capacity.features")
	unique(c, capacity.Runtimes, "capacity.runtimes", "runtimes")
	if capacity.Workers.Idle > capacity.Workers.Available {
		c.fail(InvalidValue, "capacity.workers.idle", "idle Workers are among the available ones")
	}
	totals := map[string]CapacityTotal{"cpu_millis": capacity.Totals.CPUMillis, "memory_bytes": capacity.Totals.MemoryBytes,
		"scratch_bytes": capacity.Totals.ScratchBytes, "vram_bytes": capacity.Totals.VRAMBytes, "gpus": capacity.Totals.GPUs}
	for _, key := range sortedKeys(totals) {
		if totals[key].Free > totals[key].Budget {
			c.fail(InvalidValue, "capacity.totals."+key+".free", "free is at most the budget")
		}
	}
	histogram := capacity.Histogram
	for _, pair := range []struct {
		key       string
		all, idle []int64
	}{{"memory_bytes", histogram.MemoryBytes, histogram.MemoryBytesIdle}, {"vram_bytes", histogram.VRAMBytes, histogram.VRAMBytesIdle},
		{"cpu_millis", histogram.CPUMillis, histogram.CPUMillisIdle}} {
		if len(pair.all) > 0 && pair.all[0] > capacity.Workers.Available {
			c.fail(InvalidValue, "capacity.histogram."+pair.key, "a histogram counts available Workers only")
		}
		if len(pair.idle) > 0 && pair.idle[0] > capacity.Workers.Idle {
			c.fail(InvalidValue, "capacity.histogram."+pair.key+"_idle", "an idle histogram counts idle Workers only")
			continue
		}
		for index, count := range pair.idle {
			if index < len(pair.all) && count > pair.all[index] {
				c.fail(InvalidValue, "capacity.histogram."+pair.key+"_idle", "an idle histogram counts, per bucket, some of the Workers its twin counts")
				break
			}
		}
	}
	models := []string{}
	for _, gpu := range histogram.GPUs {
		models = append(models, gpu.Model)
	}
	unique(c, models, "capacity.histogram.gpus", "GPU models")
	workerIDs, idleRooms, unordered := []string{}, int64(0), false
	for _, room := range capacity.GPURooms {
		if room.Idle {
			idleRooms++
		}
	}
	for index, room := range capacity.Rooms {
		workerIDs = append(workerIDs, room.WorkerID)
		if room.Idle {
			idleRooms++
		}
		if index > 0 {
			previous := capacity.Rooms[index-1]
			unordered = unordered || !(previous.MemoryBytes > room.MemoryBytes ||
				(previous.MemoryBytes == room.MemoryBytes && previous.WorkerID < room.WorkerID))
		}
	}
	unique(c, workerIDs, "capacity.rooms", "worker ids")
	if capacity.GPURooms != nil {
		exactIDs := slices.Clone(workerIDs)
		for index, room := range capacity.GPURooms {
			exactIDs = append(exactIDs, room.WorkerID)
			if room.GPU == nil {
				c.fail(InvalidValue, at(atIndex("capacity.gpu_rooms", index), "gpu"), "a GPU room has free GPU cards")
			}
		}
		unique(c, exactIDs, "capacity.gpu_rooms", "worker ids across rooms and GPU rooms")
		if !gpuRoomsOrdered(capacity.GPURooms) {
			c.fail(InvalidValue, "capacity.gpu_rooms", "GPU rooms are ordered by free GPU cards, the most first, then by worker id")
		}
	}
	reservedRoomRules(c, capability)
	if int64(len(capacity.Rooms)+len(capacity.GPURooms)) > capacity.Workers.Available {
		c.fail(InvalidValue, "capacity.rooms", "rooms are available Workers")
	}
	if idleRooms > capacity.Workers.Idle {
		c.fail(InvalidValue, "capacity.rooms", "idle rooms are among the idle Workers")
	}
	if unordered {
		c.fail(InvalidValue, "capacity.rooms", "rooms are ordered by free memory, the largest first, then by worker id")
	}
	if health := capacity.Health; health != nil && health.Min > health.Mean {
		c.fail(InvalidValue, "capacity.health.min", "the lowest health is at most the mean")
	}
	capacityReachabilityRules(c, capacity)
	if len(capability.Workers) > 0 {
		c.fail(InvalidValue, "workers", "an orchestrator reporting a capacity summary lists no Worker")
	}
	for _, feature := range capacity.Features {
		if !contains(capability.Features, feature) {
			c.fail(InvalidValue, "capacity.features", "a Worker feature the orchestrator does not advertise")
			break
		}
	}
	for _, workerRuntime := range capacity.Runtimes {
		if !contains(capability.Runtimes, workerRuntime) {
			c.fail(InvalidValue, "capacity.runtimes", "a Worker runtime the orchestrator does not advertise")
			break
		}
	}
	if (len(histogram.GPUs) > 0 || capacity.Totals.GPUs.Declared > 0) && !contains(capability.Features, "gpu") {
		c.fail(InvalidValue, "capacity.histogram.gpus", "GPU Workers need the gpu feature")
	}
	for index, room := range slices.Concat(capacity.Rooms, capacity.GPURooms, capacity.ReservedRooms) {
		path := atIndex("capacity.rooms", index)
		switch {
		case index >= len(capacity.Rooms)+len(capacity.GPURooms):
			path = atIndex("capacity.reserved_rooms", index-len(capacity.Rooms)-len(capacity.GPURooms))
		case index >= len(capacity.Rooms):
			path = atIndex("capacity.gpu_rooms", index-len(capacity.Rooms))
		}
		unique(c, room.Features, at(path, "features"), "features")
		workerHeadRule(c, room.Features, at(path, "features"))
		unique(c, room.Runtimes, at(path, "runtimes"), "runtimes")
		if !contains(room.Features, WorkerFeatureRunSeat) {
			c.fail(InvalidValue, at(path, "features"), "a room is a Worker listing run.seat")
		} else {
			for _, feature := range room.Features {
				if !contains(capability.Features, feature) {
					c.fail(InvalidValue, at(path, "features"), "a Worker feature the orchestrator does not advertise")
					break
				}
			}
		}
		for _, workerRuntime := range room.Runtimes {
			if !contains(capability.Runtimes, workerRuntime) {
				c.fail(InvalidValue, at(path, "runtimes"), "a Worker runtime the orchestrator does not advertise")
				break
			}
		}
		if room.GPU != nil && !contains(capability.Features, "gpu") {
			c.fail(InvalidValue, at(path, "gpu"), "a GPU Worker needs the gpu feature")
		}
	}
}

func reservedRoomRules(c *checker, capability *ActionCapability) {
	capacity := capability.Capacity
	if len(capacity.ReservedRooms) > 0 && !contains(capability.Features, FeatureRunSeatReserved) {
		c.fail(InvalidValue, "capacity.reserved_rooms", "reserved rooms come with "+FeatureRunSeatReserved)
	}
	listed := map[string]bool{}
	for index, room := range slices.Concat(capacity.Rooms, capacity.GPURooms) {
		listed[room.WorkerID] = true
		if room.Reservation != "" {
			path := atIndex("capacity.rooms", index)
			if index >= len(capacity.Rooms) {
				path = atIndex("capacity.gpu_rooms", index-len(capacity.Rooms))
			}
			c.fail(InvalidValue, at(path, "reservation"), "only a reserved room carries a reservation")
		}
	}
	for index, room := range capacity.ReservedRooms {
		if listed[room.WorkerID] {
			c.fail(InvalidValue, at(atIndex("capacity.reserved_rooms", index), "worker_id"), "a reserved room is a Worker no other room lists")
		}
		if index > 0 {
			previous := capacity.ReservedRooms[index-1]
			if !(previous.Reservation < room.Reservation || (previous.Reservation == room.Reservation && previous.WorkerID < room.WorkerID)) {
				c.fail(InvalidValue, "capacity.reserved_rooms", "reserved rooms are ordered by reservation, then by worker id")
			}
		}
	}
}

func workerHeadRule(c *checker, features []string, path string) {
	if contains(features, WorkerFeatureRunServeHead) &&
		(!contains(features, WorkerFeatureRunServe) || !contains(features, WorkerFeatureRunStreams)) {
		c.fail(InvalidValue, path, WorkerFeatureRunServeHead+" comes with run.serve and run.streams on the same Worker")
	}
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func provisionedRules(c *checker, _ map[string]any, value any) {
	var memberRanks []int64
	var attemptIDs, workerIDs []string
	for _, member := range value.(*ActionProvisioned).Members {
		memberRanks = append(memberRanks, member.Rank)
		attemptIDs = append(attemptIDs, member.AttemptID)
		workerIDs = append(workerIDs, member.WorkerID)
	}
	unique(c, memberRanks, "members", "ranks")
	unique(c, attemptIDs, "members", "attempt ids")
	unique(c, workerIDs, "members", "worker ids")
}

func offerRejectedRules(c *checker, _ map[string]any, value any) {
	unique(c, value.(*ActionOfferRejected).AttemptIDs, "attempt_ids", "attempt ids")
}

func heartbeatRules(c *checker, _ map[string]any, value any) {
	var attemptIDs []string
	for _, attempt := range value.(*ActionHeartbeat).Attempts {
		attemptIDs = append(attemptIDs, attempt.AttemptID)
	}
	unique(c, attemptIDs, "attempts", "attempt ids")
}

func resultRules(c *checker, _ map[string]any, value any) {
	result := value.(*ActionResult)
	checkFailureForStatus(c, result.Status, result.Failure != nil, "failure")
	if result.Status == "completed" && result.ExitCode != nil && *result.ExitCode != 0 {
		c.fail(InvalidValue, "exit_code", "a completed attempt exits 0")
	}
	if result.Failure != nil && result.Failure.Code == "action_exit_nonzero" && (result.ExitCode == nil || *result.ExitCode == 0) {
		c.fail(InvalidValue, "exit_code", "action_exit_nonzero carries the non-zero exit code")
	}
	var names []string
	for _, output := range result.Outputs {
		names = append(names, output.Name)
	}
	unique(c, names, "outputs", "output names")
}

func reconcileReportRules(c *checker, _ map[string]any, value any) {
	var attemptIDs []string
	for _, attempt := range value.(*ActionReconcileReport).Attempts {
		attemptIDs = append(attemptIDs, attempt.AttemptID)
	}
	unique(c, attemptIDs, "attempts", "attempt ids")
}

func ackRule(echoed, emptyWhenRefused, requiredWhenAccepted []string) rule {
	return func(c *checker, payload map[string]any, _ any) {
		accepted, _ := payload["accepted"].(bool)
		if accepted != (payload["error"] == nil) {
			c.fail(InvalidValue, "error", "an accepted ack has no error and a refused ack names one")
		}
		empty := func(value any) bool {
			list, isList := value.([]any)
			return value == nil || (isList && len(list) == 0)
		}
		if accepted {
			for _, key := range append([]string{"acked_message_id"}, echoed...) {
				if payload[key] == nil {
					c.fail(InvalidValue, key, "an accepted ack names "+key)
				}
			}
			for _, key := range requiredWhenAccepted {
				if empty(payload[key]) {
					c.fail(InvalidValue, key, "an accepted ack carries "+key)
				}
			}
			return
		}
		for _, key := range emptyWhenRefused {
			if !empty(payload[key]) {
				c.fail(InvalidValue, key, "a refused ack grants no "+key)
			}
		}
	}
}

func startAckRules(c *checker, _ map[string]any, value any) {
	var attemptIDs []string
	for _, attempt := range value.(*ActionStartAck).Attempts {
		attemptIDs = append(attemptIDs, attempt.AttemptID)
	}
	unique(c, attemptIDs, "attempts", "attempt ids")
}

func cancelAckRules(c *checker, _ map[string]any, value any) {
	var attemptIDs []string
	for _, attempt := range value.(*ActionCancelAck).Attempts {
		attemptIDs = append(attemptIDs, attempt.AttemptID)
	}
	unique(c, attemptIDs, "attempts", "attempt ids")
}

func offerRules(c *checker, _ map[string]any, value any) {
	offer := value.(*ActionOffer)
	checkShapeSize(c, offer.Shape, offer.GroupSize, "group_size")
	var executionRanks []int64
	var attemptIDs, executionIDs []string
	for _, execution := range offer.Executions {
		executionRanks = append(executionRanks, execution.Rank)
		attemptIDs = append(attemptIDs, execution.AttemptID)
		executionIDs = append(executionIDs, execution.ExecutionID)
	}
	checkRanksForShape(c, offer.Shape, executionRanks, offer.GroupSize, "executions")
	unique(c, attemptIDs, "executions", "attempt ids")
	unique(c, executionIDs, "executions", "execution ids")
	if offer.Shape == "group" {
		for index, execution := range offer.Executions {
			if execution.Attempt != offer.Executions[0].Attempt {
				c.fail(InvalidValue, at(atIndex("executions", index), "attempt"), "a group is offered at one attempt for every rank")
			}
		}
	}
}

var pinnedOCIImage = regexp.MustCompile(`^[^\s]+@sha256:[a-f0-9]{64}$`)

func sandboxRules(c *checker, sandbox map[string]any, path string) {
	image, hasImage := sandbox["oci_image"]
	_, hasFuel := sandbox["fuel"]
	command, hasCommand := sandbox["command"].([]any)
	if sandbox["runtime"] == "oci" {
		if text, _ := image.(string); !hasImage || !pinnedOCIImage.MatchString(text) {
			c.fail(InvalidValue, at(path, "oci_image"), "OCI actions need an image pinned by sha256 digest")
		}
		if hasFuel {
			c.fail(InvalidValue, at(path, "fuel"), "fuel applies to WASI only")
		}
	} else if hasImage || hasCommand {
		c.fail(InvalidValue, at(path, "oci_image"), "WASI actions take no OCI image or command")
	}
	commandBytes := 0
	for _, argument := range command {
		text, _ := argument.(string)
		commandBytes += len(text)
	}
	if commandBytes > MaxSandboxCommandBytes {
		c.fail(InvalidValue, at(path, "command"), fmt.Sprintf("the command is limited to %d bytes", MaxSandboxCommandBytes))
	}
}

func startSharedRules(c *checker, payload map[string]any, shared *StartShared) {
	sandbox, _ := payload["sandbox"].(map[string]any)
	sandboxRules(c, sandbox, "shared.sandbox")
	if shared.Placement == "external_workers" {
		for index, method := range shared.HostRPCMethods {
			if method == "secrets.get" {
				c.fail(SecretsNotSupported, atIndex("shared.host_rpc_methods", index), "secrets.get is refused on external placement in v1")
			}
		}
	}
	checkMemberLossPolicy(c, shared.MemberLossPolicy, "shared.member_loss_policy")
	checkShapeSize(c, shared.Shape, shared.GroupSize, "shared.group_size")
	if shared.Shape == "single" && shared.MemberLossPolicy != "fail" {
		c.fail(InvalidValue, "shared.member_loss_policy", "a single run only fails when its member is lost")
	}
	if (shared.Shape == "group") != (shared.Exchange != nil) {
		c.fail(InvalidValue, "shared.exchange", "an exchange session is present exactly for group runs")
	}
	if shared.Exchange != nil {
		checkExchangeLimits(c, shared.Exchange.Limits, "shared.exchange.limits")
	}
	unique(c, shared.HostRPCMethods, "shared.host_rpc_methods", "host RPC methods")
	for index, method := range shared.HostRPCMethods {
		if shared.Shape != "group" && groupOnlyHostRPCMethods[method] {
			c.fail(InvalidValue, atIndex("shared.host_rpc_methods", index), method+" needs a group run")
		}
		if method == "checkpoint.publish" && shared.CheckpointDestination == nil {
			c.fail(InvalidValue, atIndex("shared.host_rpc_methods", index), "checkpoint.publish needs a checkpoint_destination")
		}
	}
	if shared.ResumeFrom != nil {
		if shared.RetryPolicy.Resume != "checkpoint" {
			c.fail(InvalidValue, "shared.resume_from", "resume_from needs retry_policy.resume = checkpoint")
		}
		if shared.Attempt < 2 {
			c.fail(InvalidValue, "shared.resume_from", "only a relaunched attempt resumes from a checkpoint")
		}
	}
	if shared.RetryPolicy.Resume == "checkpoint" && shared.CheckpointDestination == nil {
		c.fail(InvalidValue, "shared.retry_policy.resume", "resume from checkpoint needs a checkpoint_destination")
	}
	var inputNames, outputNames, paths []string
	perRank := 0
	for _, input := range shared.Inputs {
		if input.Distribution == "per_rank" {
			perRank++
		}
		inputNames = append(inputNames, input.Name)
		paths = append(paths, input.Path)
	}
	if perRank > MaxPerRankInputs {
		c.fail(InvalidValue, "shared.inputs", fmt.Sprintf("at most %d per-rank inputs", MaxPerRankInputs))
	}
	for index, output := range shared.Outputs {
		if output.Ranks != nil {
			checkOutputRanks(c, output.Ranks, shared.GroupSize, at(atIndex("shared.outputs", index), "ranks"))
		}
		outputNames = append(outputNames, output.Name)
		paths = append(paths, output.Path)
	}
	if shared.ResumeFrom != nil {
		paths = append(paths, shared.ResumeFrom.Path)
	}
	unique(c, inputNames, "shared.inputs", "input names")
	unique(c, outputNames, "shared.outputs", "output names")
	unique(c, paths, "shared.inputs", "workspace paths")
}

func startRules(c *checker, payload map[string]any, value any) {
	start := value.(*ActionStart)
	shared, _ := payload["shared"].(map[string]any)
	startSharedRules(c, shared, &start.Shared)
	var executionRanks []int64
	var taskIDs, executionIDs, perRank []string
	for _, entry := range start.Executions {
		executionRanks = append(executionRanks, entry.Rank)
		taskIDs = append(taskIDs, entry.TaskID)
		executionIDs = append(executionIDs, entry.ExecutionID)
	}
	checkRanksForShape(c, start.Shared.Shape, executionRanks, start.Shared.GroupSize, "executions")
	unique(c, taskIDs, "executions", "task ids")
	unique(c, executionIDs, "executions", "execution ids")
	for _, input := range start.Shared.Inputs {
		if input.Distribution == "per_rank" {
			perRank = append(perRank, input.Name)
		}
	}
	sort.Strings(perRank)
	for index, entry := range start.Executions {
		names := make([]string, 0, len(entry.Inputs))
		for _, input := range entry.Inputs {
			names = append(names, input.Name)
		}
		sort.Strings(names)
		if !slices.Equal(names, perRank) {
			c.fail(InvalidValue, at(atIndex("executions", index), "inputs"), "an entry names one transfer for each per_rank input, and only those")
		}
	}
}

func membershipRules(c *checker, _ map[string]any, value any) {
	membership := value.(*ActionMembership)
	var memberRanks []int64
	var attemptIDs []string
	for _, member := range membership.Members {
		memberRanks = append(memberRanks, member.Rank)
		attemptIDs = append(attemptIDs, member.AttemptID)
	}
	for _, lost := range membership.Lost {
		memberRanks = append(memberRanks, lost.Rank)
		attemptIDs = append(attemptIDs, lost.AttemptID)
	}
	unique(c, memberRanks, "members", "ranks")
	unique(c, attemptIDs, "members", "attempt ids")
}

func cancelRules(c *checker, _ map[string]any, value any) {
	unique(c, value.(*ActionCancel).AttemptIDs, "attempt_ids", "attempt ids")
}

func capacityRoom(fields ...field) node {
	return object(slices.Concat([]field{
		req("worker_id", workerID),
		req("features", array(enum(WorkerFeatures...), 1, len(WorkerFeatures))),
		req("runtimes", array(runtime, 1, 2)),
		req("cpu_millis", nonNegativeInt),
		req("memory_bytes", nonNegativeInt),
		req("scratch_bytes", nonNegativeInt),
		opt("gpu", gpuCapability),
		opt("idle", literal(true)),
		opt("site", workerLocality),
		opt("region", workerLocality),
		opt("reachability", enum(ReachabilityClasses...)),
	}, fields)...)
}

func gpuRoomsOrdered(rooms []CapacityRoom) bool {
	cards := func(room CapacityRoom) int64 {
		if room.GPU == nil {
			return 0
		}
		return room.GPU.Count
	}
	for index := 1; index < len(rooms); index++ {
		previous, room := rooms[index-1], rooms[index]
		if !(cards(previous) > cards(room) || (cards(previous) == cards(room) && previous.WorkerID < room.WorkerID)) {
			return false
		}
	}
	return true
}
