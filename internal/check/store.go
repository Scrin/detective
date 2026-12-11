package check

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Scrin/detective/internal/report"
	"github.com/Scrin/detective/internal/store"
)

// Steps of the store's check besides the transport's.
const (
	stepDatabase = "database"
	stepVersion  = "version"
	stepTables   = "tables"
	stepRunner   = "runner"
)

// storeTLS says how the store's connections use TLS, by store.Store.TLS.
var storeTLS = map[string]string{
	store.TLSVerified:   "verified, the server's certificate and name (sslmode=verify-full)",
	store.TLSCA:         "the server's certificate verified, not its name (sslmode=verify-ca)",
	store.TLSUnverified: "encrypted, but any server is taken (sslmode=require)",
	store.TLSOptional:   "only when the server offers it, else plain (sslmode=prefer or allow)",
	store.TLSNone:       "none (sslmode=disable)",
}

// checkStore checks the store's database: the connection, its TLS, the server's version, and whether Detective can
// keep its tables there. It reads and changes nothing.
func (c *Checker) checkStore(ctx context.Context) *report.Section {
	res := &report.Section{Name: "store"}
	st, err := store.New(c.cfg.Store, "check")
	if err != nil {
		res.Add(report.Item{
			Name: stepConfig, Status: report.Fail, Detail: err.Error(),
			Hint: "store.url is a libpq URL, such as postgres://detective@db.example.com:5432/detective?sslmode=verify-full",
		})
		return res
	}
	defer st.Close()
	host, database, user := st.Target()
	res.URL = fmt.Sprintf("postgres://%s@%s/%s", user, host, database)
	if h := st.PlainCredential(); h != "" {
		res.Add(report.Item{
			Name: stepAuth, Status: report.Warn,
			Detail: "the password goes to " + h + " " + strings.TrimSuffix(storeTLS[st.TLS()], ")") + "), readable on the way",
			Hint:   "use sslmode=verify-full with sslrootcert, or reach the database over a private network",
		})
	}
	ictx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	in, err := st.Inspect(ictx)
	if err != nil {
		res.Add(storeFailure(err, host))
		return res
	}
	tlsDetail := storeTLS[st.TLS()]
	if !in.Encrypted && st.TLS() == store.TLSOptional {
		tlsDetail += "; this connection went plain"
	}
	res.Add(report.Item{Name: stepTLS, Status: report.OK, Detail: tlsDetail})
	res.Add(report.Item{Name: stepDatabase, Status: report.OK, Detail: fmt.Sprintf("%s as %s", database, user)})
	if in.ServerNum < store.MinServer {
		res.Add(report.Item{
			Name: stepVersion, Status: report.Fail, Detail: "PostgreSQL " + in.Server,
			Hint: "Detective needs PostgreSQL 15 or newer",
		})
		return res
	}
	res.Add(report.Item{Name: stepVersion, Status: report.OK, Detail: "PostgreSQL " + in.Server})
	res.Add(storeTables(in))
	c.alertHeard, c.storeRead = in.AlertHeard, true
	runner := report.Item{Name: stepRunner, Status: report.Info, Detail: "no Detective runs on it"}
	if in.Holder != "" {
		runner.Detail = in.Holder + " runs on it; another `detective run` here would wait until it stops"
	}
	res.AddCap(runner)
	return res
}

// storeTables says whether Detective's tables are there and current, or whether it can create them.
func storeTables(in store.Inspection) report.Item {
	it := report.Item{Name: stepTables, Status: report.OK}
	switch {
	case in.SchemaName == "":
		it.Status, it.Detail = report.Fail, "the connection's search_path names no schema that exists"
		it.Hint = "create the schema, or set search_path for the role, such as ALTER ROLE detective SET search_path = detective"
	case in.Schema == 0 && !in.CanCreate:
		it.Status, it.Detail = report.Fail, "none yet, and this role may not create them in schema "+in.SchemaName
		it.Hint = "make the role own the database, or GRANT CREATE ON SCHEMA " + in.SchemaName + " to it"
	case in.Schema == 0:
		it.Detail = "none yet: Detective creates them in schema " + in.SchemaName + " when it starts"
	case in.Schema > in.Latest:
		it.Status, it.Detail = report.Fail, fmt.Sprintf("schema %d, newer than this Detective's %d", in.Schema, in.Latest)
		it.Hint = "a newer Detective has used this database: run that version, or restore a backup from before it"
	case in.Schema < in.Latest:
		it.Detail = fmt.Sprintf("schema %d in %s; Detective brings it to %d when it starts", in.Schema, in.SchemaName, in.Latest)
	default:
		it.Detail = fmt.Sprintf("schema %d in %s, current", in.Schema, in.SchemaName)
	}
	return it
}

// storeFailure names the step a connection to the store failed at, and what to change.
func storeFailure(err error, host string) report.Item {
	var dns *net.DNSError
	var op *net.OpError
	var pg *pgconn.PgError
	var unknownCA x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var record tls.RecordHeaderError
	switch {
	case errors.As(err, &dns):
		return report.Item{Name: stepDNS, Status: report.Fail, Detail: "can't resolve " + dns.Name, Hint: "check the host in store.url"}
	case errors.As(err, &unknownCA), errors.As(err, &hostname), errors.As(err, &invalid), errors.As(err, &record):
		return report.Item{
			Name: stepTLS, Status: report.Fail, Detail: err.Error(),
			Hint: "check sslrootcert in store.url against the server's certificate, and that the host is the name on it",
		}
	case strings.Contains(err.Error(), "server refused TLS connection"):
		return report.Item{
			Name: stepTLS, Status: report.Fail, Detail: "the server doesn't offer TLS",
			Hint: "turn TLS on in the server (ssl = on), or use sslmode=disable on a private network",
		}
	case errors.As(err, &pg) && (pg.Code == "28P01" || pg.Code == "28000"):
		return report.Item{
			Name: stepAuth, Status: report.Fail, Detail: pg.Message,
			Hint: "check the user in store.url and the password in store.password_file; the server's pg_hba.conf must let this host in as that user",
		}
	case errors.As(err, &pg) && pg.Code == "3D000":
		return report.Item{
			Name: stepDatabase, Status: report.Fail, Detail: pg.Message,
			Hint: "create the database, owned by Detective's role, or fix its name in store.url",
		}
	case errors.As(err, &op) && op.Op == "dial":
		if op.Addr != nil {
			host = op.Addr.String()
		}
		return report.Item{
			Name: stepTCP, Status: report.Fail, Detail: fmt.Sprintf("can't connect to %s: %v", host, op.Err),
			Hint: "check the host and port in store.url, and that PostgreSQL listens there and lets this host through",
		}
	}
	return report.Item{Name: stepDatabase, Status: report.Fail, Detail: err.Error()}
}
