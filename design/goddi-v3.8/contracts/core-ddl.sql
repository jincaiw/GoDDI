-- Reference schema only; run in empty test database, NOT against existing production.
-- Separate lease/control stores may be adopted after migration/POC; FK here models lease-local relations.
PRAGMA foreign_keys=ON;
CREATE TABLE owner_state (
 cluster_id TEXT PRIMARY KEY, node_id TEXT NOT NULL, epoch INTEGER NOT NULL CHECK(epoch>=1),
 role TEXT NOT NULL CHECK(role IN ('owner','mirror','fenced')), proof_hash BLOB NOT NULL CHECK(length(proof_hash)=32),
 updated_at TEXT NOT NULL
) STRICT;
CREATE TABLE scope_group (
 id TEXT PRIMARY KEY, cluster_id TEXT NOT NULL REFERENCES owner_state(cluster_id), revision INTEGER NOT NULL CHECK(revision>=1)
) STRICT;
CREATE TABLE lease_binding (
 id TEXT PRIMARY KEY, scope_group_id TEXT NOT NULL REFERENCES scope_group(id), network_space_id TEXT NOT NULL,
 family INTEGER NOT NULL CHECK(family IN (4,6)), address BLOB NOT NULL,
 prefix_len INTEGER NOT NULL CHECK(prefix_len BETWEEN 0 AND 128), client_key BLOB NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('offered','active','released','expired','quarantine')),
 version INTEGER NOT NULL CHECK(version>=1), owner_epoch INTEGER NOT NULL CHECK(owner_epoch>=1),
 expires_at TEXT NOT NULL,
 CHECK((family=4 AND length(address)=4 AND prefix_len=32) OR (family=6 AND length(address)=16)),
 UNIQUE(scope_group_id,id)
) STRICT;
-- Exact address/prefix uniqueness is necessary, not sufficient: check overlapping PD and pools in transaction.
CREATE UNIQUE INDEX active_binding ON lease_binding(network_space_id,family,address,prefix_len)
 WHERE state IN ('offered','active','quarantine');
CREATE TABLE stream_cursor (
 cluster_id TEXT NOT NULL REFERENCES owner_state(cluster_id), epoch INTEGER NOT NULL CHECK(epoch>=1),
 stream TEXT NOT NULL CHECK(stream IN ('lease','facts')), seq INTEGER NOT NULL CHECK(seq>=0),
 hash BLOB NOT NULL CHECK(length(hash)=32), PRIMARY KEY(cluster_id,epoch,stream)
) STRICT;
CREATE TABLE event_log (
 cluster_id TEXT NOT NULL, epoch INTEGER NOT NULL, stream TEXT NOT NULL, seq INTEGER NOT NULL CHECK(seq>=1),
 event_id TEXT NOT NULL UNIQUE, prev_hash BLOB NOT NULL CHECK(length(prev_hash)=32),
 payload_hash BLOB NOT NULL CHECK(length(payload_hash)=32), event_hash BLOB NOT NULL CHECK(length(event_hash)=32),
 payload BLOB NOT NULL, created_at TEXT NOT NULL,
 PRIMARY KEY(cluster_id,epoch,stream,seq),
 FOREIGN KEY(cluster_id,epoch,stream) REFERENCES stream_cursor(cluster_id,epoch,stream)
) STRICT;
CREATE TABLE peer_cursor (
 cluster_id TEXT NOT NULL, epoch INTEGER NOT NULL, stream TEXT NOT NULL, peer_id TEXT NOT NULL,
 seq INTEGER NOT NULL CHECK(seq>=0), hash BLOB NOT NULL CHECK(length(hash)=32), receipt BLOB NOT NULL,
 PRIMARY KEY(cluster_id,epoch,stream,peer_id),
 FOREIGN KEY(cluster_id,epoch,stream) REFERENCES stream_cursor(cluster_id,epoch,stream)
) STRICT;
CREATE TABLE uncertain_pool (
 id TEXT PRIMARY KEY, scope_group_id TEXT NOT NULL REFERENCES scope_group(id), prior_epoch INTEGER NOT NULL CHECK(prior_epoch>=1),
 start_addr BLOB NOT NULL, end_addr BLOB NOT NULL, earliest_safe_reuse_at TEXT, evidence_hash BLOB NOT NULL CHECK(length(evidence_hash)=32),
 resolved_at TEXT, CHECK(length(start_addr)=length(end_addr) AND length(start_addr) IN (4,16) AND start_addr<=end_addr)
) STRICT;
CREATE TABLE takeover_case (
 id TEXT PRIMARY KEY, cluster_id TEXT NOT NULL REFERENCES owner_state(cluster_id), expected_epoch INTEGER NOT NULL CHECK(expected_epoch>=1),
 actor_id TEXT NOT NULL, mfa_at TEXT NOT NULL, reason TEXT NOT NULL, evidence_hash BLOB NOT NULL CHECK(length(evidence_hash)=32),
 challenge_hash BLOB NOT NULL UNIQUE CHECK(length(challenge_hash)=32), expires_at TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('prepared','executed','rejected','expired')), executed_at TEXT
) STRICT;
CREATE TABLE config_bundle (
 revision INTEGER PRIMARY KEY CHECK(revision>=1), parent_revision INTEGER, hash BLOB NOT NULL CHECK(length(hash)=32),
 signature BLOB NOT NULL, payload BLOB NOT NULL, created_at TEXT NOT NULL
) STRICT;
CREATE TABLE bundle_receipt (
 revision INTEGER NOT NULL REFERENCES config_bundle(revision), node_id TEXT NOT NULL,
 hash BLOB NOT NULL CHECK(length(hash)=32), applied_at TEXT NOT NULL, PRIMARY KEY(revision,node_id)
) STRICT;
CREATE TABLE projection_inbox (
 consumer TEXT NOT NULL, event_id TEXT NOT NULL, payload_hash BLOB NOT NULL CHECK(length(payload_hash)=32),
 applied_at TEXT NOT NULL, PRIMARY KEY(consumer,event_id)
) STRICT;
-- CAS + event append + cursor advance + outbox creation + lease commit are one writer transaction.
-- Hash continuity, role/epoch gate, monotonic cursor, active prefix containment, durable fsync and approval checks
-- are enforced by service layer and verified by integration tests; DDL alone does not enforce them.

-- V3.1 reference additions: one authority DB, never run as a production migration.
CREATE TABLE allocation_revision (
 cluster_id TEXT PRIMARY KEY REFERENCES owner_state(cluster_id),
 revision INTEGER NOT NULL CHECK(revision>=1), hash BLOB NOT NULL CHECK(length(hash)=32)
) STRICT;
CREATE TABLE replication_transaction (
 cluster_id TEXT NOT NULL REFERENCES owner_state(cluster_id), epoch INTEGER NOT NULL CHECK(epoch>=1),
 tx_id TEXT NOT NULL UNIQUE, lease_first INTEGER NOT NULL CHECK(lease_first>=1),
 lease_last INTEGER NOT NULL CHECK(lease_last>=lease_first),
 facts_first INTEGER NOT NULL CHECK(facts_first>=1), facts_last INTEGER NOT NULL CHECK(facts_last>=facts_first),
 lease_hash BLOB NOT NULL CHECK(length(lease_hash)=32), facts_hash BLOB NOT NULL CHECK(length(facts_hash)=32),
 config_revision INTEGER NOT NULL CHECK(config_revision>=1), manifest_hash BLOB NOT NULL CHECK(length(manifest_hash)=32),
 PRIMARY KEY(cluster_id,epoch,lease_first), UNIQUE(cluster_id,epoch,facts_first)
) STRICT;
CREATE TABLE promise_record (
 lease_id TEXT NOT NULL REFERENCES lease_binding(id), lease_version INTEGER NOT NULL CHECK(lease_version>=1),
 epoch INTEGER NOT NULL CHECK(epoch>=1), tx_id TEXT NOT NULL REFERENCES replication_transaction(tx_id),
 latest_possible_send_at TEXT NOT NULL, conservative_expiry_at TEXT NOT NULL,
 PRIMARY KEY(lease_id,lease_version), CHECK(conservative_expiry_at>=latest_possible_send_at)
) STRICT;
CREATE TABLE authority_audit (
 event_id TEXT PRIMARY KEY, cluster_id TEXT NOT NULL REFERENCES owner_state(cluster_id), epoch INTEGER NOT NULL CHECK(epoch>=1),
 case_id TEXT NOT NULL REFERENCES takeover_case(id), event_kind TEXT NOT NULL CHECK(event_kind IN ('intent','committed','rejected')),
 actor_id TEXT NOT NULL, evidence_hash BLOB NOT NULL CHECK(length(evidence_hash)=32), created_at TEXT NOT NULL,
 UNIQUE(case_id,event_kind)
) STRICT;
-- Real execution must make epoch/challenge consumption/uncertain ranges/authority_audit durable together.
-- SQL date comparisons above assume UTC fixed-width canonical format, enforced by the application.
-- Event contiguity/transaction manifest semantics and PD overlap require service-layer validation.

-- V3.2 reference: new supplemental tables; actual migration generated from G0 schema audit.
-- Timestamps in NEW hot-path tables: UTC signed integer epoch milliseconds, no text sorting.
-- Infinity and unknown are explicit NULL upper bounds, never zero or max-int arithmetic.
CREATE TABLE authority_activation (
 cluster_id TEXT NOT NULL REFERENCES owner_state(cluster_id), revision INTEGER NOT NULL CHECK(revision>=1),
 tx_id TEXT NOT NULL UNIQUE REFERENCES replication_transaction(tx_id), epoch INTEGER NOT NULL CHECK(epoch>=1),
 command_id TEXT NOT NULL UNIQUE, content_hash BLOB NOT NULL CHECK(length(content_hash)=32),
 bundle_bytes BLOB NOT NULL CHECK(length(bundle_bytes)>0), committed_at_ms INTEGER NOT NULL CHECK(committed_at_ms>=0),
 PRIMARY KEY(cluster_id,revision)
) STRICT;
-- Persistent attempt not "packet sent"; time bound includes packet/network uncertainty.
CREATE TABLE ack_attempt (
 attempt_id TEXT PRIMARY KEY, lease_id TEXT NOT NULL REFERENCES lease_binding(id),
 lease_version INTEGER NOT NULL CHECK(lease_version>=1), epoch INTEGER NOT NULL CHECK(epoch>=1),
 tx_id TEXT NOT NULL REFERENCES replication_transaction(tx_id), config_revision INTEGER NOT NULL CHECK(config_revision>=1),
 boot_id TEXT NOT NULL, latest_send_ms INTEGER NOT NULL CHECK(latest_send_ms>=0),
 lease_duration_s INTEGER NOT NULL CHECK(lease_duration_s BETWEEN 1 AND 4294967294),
 network_margin_ms INTEGER NOT NULL CHECK(network_margin_ms>=0),
 safe_reuse_ms INTEGER NOT NULL CHECK(safe_reuse_ms>=latest_send_ms),
 CHECK(safe_reuse_ms-latest_send_ms>=lease_duration_s*1000+network_margin_ms),
 UNIQUE(lease_id,lease_version,attempt_id)
) STRICT;
-- Authorization context and exact command result, same authority transaction as high-risk effect.
CREATE TABLE authority_command (
 command_id TEXT PRIMARY KEY, actor_id TEXT NOT NULL, endpoint TEXT NOT NULL,
 idempotency_key TEXT NOT NULL CHECK(length(idempotency_key) BETWEEN 16 AND 128),
 request_hash BLOB NOT NULL CHECK(length(request_hash)=32),
 epoch INTEGER NOT NULL CHECK(epoch>=1), outcome TEXT NOT NULL CHECK(outcome IN ('committed','rejected')),
 result_ref TEXT NOT NULL, recorded_at_ms INTEGER NOT NULL CHECK(recorded_at_ms>=0),
 UNIQUE(actor_id,endpoint,idempotency_key)
) STRICT;
CREATE TABLE durable_fence_record (
 fence_id TEXT PRIMARY KEY, cluster_id TEXT NOT NULL REFERENCES owner_state(cluster_id),
 node_id TEXT NOT NULL, old_epoch INTEGER NOT NULL CHECK(old_epoch>=1), boot_id TEXT NOT NULL,
 evidence_hash BLOB NOT NULL CHECK(length(evidence_hash)=32),
 method TEXT NOT NULL CHECK(method IN ('local_revoke','physical_isolation','network_isolation','authenticated_power')),
 last_possible_send_ms INTEGER CHECK(last_possible_send_ms>=0),
 verified_at_ms INTEGER NOT NULL CHECK(verified_at_ms>=0),
 state TEXT NOT NULL CHECK(state IN ('verified','lost','retired'))
) STRICT;
-- New scope/range checks remain service-layer, not falsely claimed by exact-address index.
-- No SQL field or update itself grants permission to send; process-local permit + external exclusion is required.
