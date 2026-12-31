package server6

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/insomniacslk/dhcp/dhcpv6"
)

const serverUUIDKey = "dhcpv6_server_uuid"

// ServerID returns a DUID-UUID (RFC 6355) local to this lease store. The
// listener must keep its identifier across restarts and interface changes.
// Never rotate an unreadable identifier under existing clients.
func (s *SQLStore) ServerID(ctx context.Context) (ServerID, error) {
	const read = "SELECT value FROM dataplane_meta WHERE key=?"
	var raw string
	err := s.DB.QueryRowContext(ctx, read, serverUUIDKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		id, genErr := uuid.NewRandom()
		if genErr != nil {
			return ServerID{}, genErr
		}
		// Concurrent first starts must read back the same persisted winner.
		if _, err = s.DB.ExecContext(ctx,
			"INSERT INTO dataplane_meta(key,value) VALUES(?,?) ON CONFLICT(key) DO NOTHING",
			serverUUIDKey, id.String()); err != nil {
			return ServerID{}, fmt.Errorf("persist DHCPv6 server UUID: %w", err)
		}
		err = s.DB.QueryRowContext(ctx, read, serverUUIDKey).Scan(&raw)
	}
	if err != nil {
		return ServerID{}, fmt.Errorf("read DHCPv6 server UUID: %w", err)
	}
	return uuidServerID(raw)
}

func uuidServerID(raw string) (ServerID, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id.Version() != 4 || id.Variant() != uuid.RFC4122 || id.String() != raw {
		return ServerID{}, errors.New("invalid persisted DHCPv6 server UUID")
	}
	return ServerID{DUID: &dhcpv6.DUIDUUID{UUID: id}}, nil
}
