//go:build !no_mysql

package sqlstore

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/go-sql-driver/mysql"

	"github.com/snclabs/ctxvault/internal/backend"
)

func init() {
	register(mysqlDialect, []string{"mariadb", "tidb", "percona", "aurora-mysql"}, "github.com/go-sql-driver/mysql", mysqlDSN)
}

// mysqlDSN accepts the driver's own form (user:pass@tcp(host:3306)/db) or a
// URL (mysql://user:pass@host:3306/db?param=value).
func mysqlDSN(c backend.Config) (string, error) {
	var cfg *mysql.Config
	if strings.HasPrefix(c.DSN, "mysql://") || strings.HasPrefix(c.DSN, "mariadb://") {
		u, err := url.Parse(c.DSN)
		if err != nil {
			return "", fmt.Errorf("dsn: %v", err)
		}
		cfg = mysql.NewConfig()
		cfg.Net = "tcp"
		cfg.Addr = u.Host
		if u.Port() == "" {
			cfg.Addr = u.Hostname() + ":3306"
		}
		cfg.User = u.User.Username()
		cfg.Passwd, _ = u.User.Password()
		cfg.DBName = strings.TrimPrefix(u.Path, "/")
		params := map[string]string{}
		for k, v := range u.Query() {
			params[k] = v[0]
		}
		if len(params) > 0 {
			raw := cfg.FormatDSN()
			sep := "?"
			if strings.Contains(raw, "?") {
				sep = "&"
			}
			q := url.Values{}
			for k, v := range params {
				q.Set(k, v)
			}
			parsed, err := mysql.ParseDSN(raw + sep + q.Encode())
			if err != nil {
				return "", fmt.Errorf("dsn: %v", err)
			}
			cfg = parsed
		}
	} else {
		parsed, err := mysql.ParseDSN(c.DSN)
		if err != nil {
			return "", fmt.Errorf("dsn: %v", err)
		}
		cfg = parsed
	}
	tlsCfg, err := c.TLS.Config()
	if err != nil {
		return "", err
	}
	if tlsCfg != nil {
		name := "ctxvault-" + c.Name
		if err := mysql.RegisterTLSConfig(name, tlsCfg); err != nil {
			return "", err
		}
		cfg.TLSConfig = name
	}
	cfg.MultiStatements = false
	return cfg.FormatDSN(), nil
}
