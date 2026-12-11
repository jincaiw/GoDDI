-- +goose Up
-- The DHCP lease plane projects the addresses IPAM has fenced off. A fence
-- change must invalidate the lease planes' DHCP copy, or the projection only
-- refreshes when some unrelated scope edit happens to bump the revision -- and an
-- address fenced today was handed out until then.
--
-- Only the fenced statuses trigger: the lease plane's observation path writes
-- ordinary status rows constantly, and a bump per write would make every DHCP
-- sync a full re-push. A row entering or leaving a fenced status is rare and
-- operator-driven, which is exactly what the projection must track.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_dp_rev_ipam_fenced_ins
AFTER INSERT ON ipam_addresses
WHEN NEW.status IN ('gateway','excluded','reserved','static','conflict')
BEGIN
    UPDATE dataplane_revision SET revision = revision + 1, updated_at = datetime('now') WHERE domain = 'dhcp';
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_dp_rev_ipam_fenced_upd
AFTER UPDATE OF status ON ipam_addresses
WHEN NEW.status IN ('gateway','excluded','reserved','static','conflict')
      OR OLD.status IN ('gateway','excluded','reserved','static','conflict')
BEGIN
    UPDATE dataplane_revision SET revision = revision + 1, updated_at = datetime('now') WHERE domain = 'dhcp';
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_dp_rev_ipam_fenced_del
AFTER DELETE ON ipam_addresses
WHEN OLD.status IN ('gateway','excluded','reserved','static','conflict')
BEGIN
    UPDATE dataplane_revision SET revision = revision + 1, updated_at = datetime('now') WHERE domain = 'dhcp';
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER IF EXISTS trg_dp_rev_ipam_fenced_del;
DROP TRIGGER IF EXISTS trg_dp_rev_ipam_fenced_upd;
DROP TRIGGER IF EXISTS trg_dp_rev_ipam_fenced_ins;
