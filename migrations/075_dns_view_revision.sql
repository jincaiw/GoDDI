-- +goose Up
-- The existing dns_zones trigger covers a change of binding. CIDR and
-- priority changes also require publication when no zone row is touched.
UPDATE dataplane_revision SET revision=revision+1, updated_at=datetime('now')
WHERE domain='dns' AND (EXISTS(SELECT 1 FROM dns_views)
    OR EXISTS(SELECT 1 FROM dns_zones WHERE COALESCE(view_id,'')<>''));

-- +goose StatementBegin
CREATE TRIGGER trg_dp_rev_dns_views_ins
AFTER INSERT ON dns_views
BEGIN
    UPDATE dataplane_revision SET revision=revision+1, updated_at=datetime('now') WHERE domain='dns';
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER trg_dp_rev_dns_views_upd
AFTER UPDATE ON dns_views
BEGIN
    UPDATE dataplane_revision SET revision=revision+1, updated_at=datetime('now') WHERE domain='dns';
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER trg_dp_rev_dns_views_del
AFTER DELETE ON dns_views
BEGIN
    UPDATE dataplane_revision SET revision=revision+1, updated_at=datetime('now') WHERE domain='dns';
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER IF EXISTS trg_dp_rev_dns_views_del;
DROP TRIGGER IF EXISTS trg_dp_rev_dns_views_upd;
DROP TRIGGER IF EXISTS trg_dp_rev_dns_views_ins;
