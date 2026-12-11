package store

import (
	"context"
	"crypto/tls"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// MinServer is the oldest PostgreSQL Detective supports, as server_version_num has it.
const MinServer = 150000

// Inspection is what `detective check` reports about the store's database.
type Inspection struct {
	// Server is the server's version, such as 17.12, and ServerNum the same as a number, such as 170012.
	Server    string
	ServerNum int
	// Encrypted is whether this connection went over TLS.
	Encrypted bool
	// SchemaName is where the tables are, or would be: the connection's current schema, "" when its search_path names
	// none that exists.
	SchemaName string
	// Schema is the version of Detective's tables, 0 before Detective's first start; Latest is the one this Detective
	// brings them to.
	Schema, Latest int
	// CanCreate is whether the role may create tables in SchemaName.
	CanCreate bool
	// Holder is the application name of the Detective running on the database, "" when none is.
	Holder string
	// AlertHeard is when an alert from the webhook was last heard of, zero when none has been, or there's no alerts
	// table yet.
	AlertHeard time.Time
}

// Inspect connects once and reads what `detective check` reports. It changes nothing.
func (s *Store) Inspect(ctx context.Context) (Inspection, error) {
	out := Inspection{Latest: latestSchema()}
	cc := s.conn.Copy()
	if err := s.setPassword(cc); err != nil {
		return out, err
	}
	c, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return out, err
	}
	defer func() { _ = c.Close(context.WithoutCancel(ctx)) }()
	_, out.Encrypted = c.PgConn().Conn().(*tls.Conn)
	var schema *string
	var tables bool
	if err := c.QueryRow(ctx, `SELECT current_setting('server_version_num')::int, split_part(current_setting('server_version'), ' ', 1),
		current_schema(), COALESCE(has_schema_privilege(current_schema(), 'CREATE'), false), to_regclass('schema_migrations') IS NOT NULL`).
		Scan(&out.ServerNum, &out.Server, &schema, &out.CanCreate, &tables); err != nil {
		return out, err
	}
	if schema != nil {
		out.SchemaName = *schema
	}
	if tables {
		if err := c.QueryRow(ctx, `SELECT COALESCE(max(version), 0) FROM schema_migrations`).Scan(&out.Schema); err != nil {
			return out, err
		}
	}
	if out.Holder, err = lockHolder(ctx, c); err != nil {
		return out, err
	}
	var alerts bool
	if err := c.QueryRow(ctx, `SELECT to_regclass('alerts') IS NOT NULL`).Scan(&alerts); err != nil {
		return out, err
	}
	if alerts {
		var heard *time.Time
		if err := c.QueryRow(ctx, `SELECT max(last_seen) FROM alerts`).Scan(&heard); err != nil {
			return out, err
		}
		if heard != nil {
			out.AlertHeard = *heard
		}
	}
	return out, nil
}

// latestSchema is the version of the newest migration.
func latestSchema() int {
	names, _ := fs.Glob(migrations, "migrations/*.sql")
	latest := 0
	for _, name := range names {
		var v int
		if _, err := fmt.Sscanf(strings.TrimPrefix(name, "migrations/"), "%d_", &v); err == nil {
			latest = max(latest, v)
		}
	}
	return latest
}
