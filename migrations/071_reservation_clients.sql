-- +goose Up
-- Keep the optional client-id association in step with its V1 reservation.
-- A different MAC requires a fresh identity review, never silent reassignment.
-- +goose StatementBegin
CREATE TRIGGER reservation_identity_update BEFORE UPDATE OF mac_address,scope_id,ip_address,enabled ON dhcp_reservations
WHEN EXISTS (SELECT 1 FROM dhcp_reservation_identity WHERE reservation_id=OLD.id)
BEGIN
    SELECT CASE WHEN NEW.mac_address<>OLD.mac_address OR NEW.scope_id<>OLD.scope_id
        THEN RAISE(ABORT, 'reservation identity change requires a new reservation') END;
    UPDATE dhcp_reservation_identity SET ip_address=NEW.ip_address,enabled=NEW.enabled
        WHERE reservation_id=OLD.id;
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER reservation_identity_delete AFTER DELETE ON dhcp_reservations
BEGIN
    DELETE FROM dhcp_reservation_identity WHERE reservation_id=OLD.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER reservation_identity_delete;
DROP TRIGGER reservation_identity_update;
