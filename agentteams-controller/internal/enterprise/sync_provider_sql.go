package enterprise

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/microsoft/go-mssqldb"
)

func init() {
	RegisterSyncProvider(&sqlSyncProvider{providerName: "postgres", driverName: "pgx"})
	RegisterSyncProvider(&sqlSyncProvider{providerName: "mysql", driverName: "mysql"})
	// KingbaseES speaks the PostgreSQL wire protocol; reuse the pgx driver.
	RegisterSyncProvider(&sqlSyncProvider{providerName: "kingbase", driverName: "pgx"})
	RegisterSyncProvider(&sqlSyncProvider{providerName: "sqlserver", driverName: "sqlserver"})
}

// sqlSyncProvider reads departments and users from a SQL database. Credentials
// hold either a complete "dsn" or separate "password" (with connection fields
// in Options). Options: departmentsQuery, usersQuery, host, port, database,
// user, sslmode (postgres), timeoutSeconds, maxRows. Results are mapped with
// SyncMapping.
type sqlSyncProvider struct {
	providerName string
	driverName   string
}

func (p *sqlSyncProvider) Kind() string     { return SyncKindDatabase }
func (p *sqlSyncProvider) Provider() string { return p.providerName }

func (p *sqlSyncProvider) Validate(cfg *SyncSource, creds map[string]string) error {
	if strings.TrimSpace(cfg.Options["departmentsQuery"]) == "" {
		return fmt.Errorf("%s 同步源缺少 options.departmentsQuery", p.providerName)
	}
	if strings.TrimSpace(cfg.Options["usersQuery"]) == "" {
		return fmt.Errorf("%s 同步源缺少 options.usersQuery", p.providerName)
	}
	if _, err := sqlTimeout(cfg.Options); err != nil {
		return err
	}
	if _, err := sqlMaxRows(cfg.Options); err != nil {
		return err
	}
	if strings.TrimSpace(creds["dsn"]) != "" {
		return nil
	}
	for _, key := range []string{"host", "database", "user"} {
		if strings.TrimSpace(cfg.Options[key]) == "" {
			return fmt.Errorf("%s 同步源缺少凭据 dsn，或 options.%s", p.providerName, key)
		}
	}
	if p.providerName == "postgres" || p.providerName == "mysql" || p.providerName == "kingbase" || p.providerName == "sqlserver" {
		if port := strings.TrimSpace(cfg.Options["port"]); port != "" {
			if n, err := strconv.Atoi(port); err != nil || n <= 0 || n > 65535 {
				return fmt.Errorf("options.port 无效")
			}
		}
	}
	return nil
}

func (p *sqlSyncProvider) buildDSN(cfg *SyncSource, creds map[string]string) (string, error) {
	if dsn := strings.TrimSpace(creds["dsn"]); dsn != "" {
		return dsn, nil
	}
	host := strings.TrimSpace(cfg.Options["host"])
	database := strings.TrimSpace(cfg.Options["database"])
	user := strings.TrimSpace(cfg.Options["user"])
	password := creds["password"]
	port := strings.TrimSpace(cfg.Options["port"])
	switch p.providerName {
	case "postgres", "kingbase":
		if port == "" {
			port = "5432"
		}
		u := url.URL{Scheme: "postgres", Host: net.JoinHostPort(host, port), Path: "/" + database}
		if password != "" {
			u.User = url.UserPassword(user, password)
		} else {
			u.User = url.User(user)
		}
		q := u.Query()
		sslmode := strings.TrimSpace(cfg.Options["sslmode"])
		if sslmode == "" {
			sslmode = "disable"
		}
		q.Set("sslmode", sslmode)
		u.RawQuery = q.Encode()
		return u.String(), nil
	case "sqlserver":
		if port == "" {
			port = "1433"
		}
		u := url.URL{Scheme: "sqlserver", Host: net.JoinHostPort(host, port)}
		if user != "" || password != "" {
			u.User = url.UserPassword(user, password)
		}
		q := u.Query()
		q.Set("database", database)
		if encrypt := strings.TrimSpace(cfg.Options["encrypt"]); encrypt != "" {
			q.Set("encrypt", encrypt)
		}
		u.RawQuery = q.Encode()
		return u.String(), nil
	case "mysql":
		if port == "" {
			port = "3306"
		}
		mc := mysqldriver.NewConfig()
		mc.User = user
		mc.Passwd = password
		mc.Net = "tcp"
		mc.Addr = net.JoinHostPort(host, port)
		mc.DBName = database
		mc.ParseTime = true
		mc.Params = map[string]string{"charset": "utf8mb4"}
		return mc.FormatDSN(), nil
	default:
		return "", fmt.Errorf("不支持的数据库类型：%s", p.providerName)
	}
}

func (p *sqlSyncProvider) Fetch(ctx context.Context, cfg *SyncSource, creds map[string]string) (*SyncDirectory, error) {
	dsn, err := p.buildDSN(cfg, creds)
	if err != nil {
		return nil, err
	}
	timeout, err := sqlTimeout(cfg.Options)
	if err != nil {
		return nil, err
	}
	maxRows, err := sqlMaxRows(cfg.Options)
	if err != nil {
		return nil, err
	}
	queryCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	db, err := sql.Open(p.driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败：%w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(2)
	if err := db.PingContext(queryCtx); err != nil {
		return nil, fmt.Errorf("连接数据库失败：%w", err)
	}
	deptRows, err := queryRows(queryCtx, db, cfg.Options["departmentsQuery"], maxRows)
	if err != nil {
		return nil, fmt.Errorf("查询部门失败：%w", err)
	}
	userRows, err := queryRows(queryCtx, db, cfg.Options["usersQuery"], maxRows)
	if err != nil {
		return nil, fmt.Errorf("查询用户失败：%w", err)
	}
	return rowsToDirectory(deptRows, userRows, cfg.Mapping)
}

func sqlTimeout(options map[string]string) (time.Duration, error) {
	raw := strings.TrimSpace(options["timeoutSeconds"])
	if raw == "" {
		return 15 * time.Second, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > 120 {
		return 0, fmt.Errorf("options.timeoutSeconds 必须为 1-120 的整数")
	}
	return time.Duration(n) * time.Second, nil
}

func sqlMaxRows(options map[string]string) (int, error) {
	raw := strings.TrimSpace(options["maxRows"])
	if raw == "" {
		return 10000, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > 100000 {
		return 0, fmt.Errorf("options.maxRows 必须为 1-100000 的整数")
	}
	return n, nil
}

func queryRows(ctx context.Context, db *sql.DB, query string, maxRows int) ([]map[string]any, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0)
	for rows.Next() {
		if len(out) >= maxRows {
			return nil, fmt.Errorf("查询结果超过最大行数 %d", maxRows)
		}
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(cols))
		for i, col := range cols {
			row[col] = sqlValue(values[i])
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func sqlValue(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case []byte:
		return strings.TrimSpace(string(t))
	case time.Time:
		return t.UTC().Format(time.RFC3339)
	case string:
		return strings.TrimSpace(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	case json.Number:
		return t.String()
	default:
		return fmt.Sprint(t)
	}
}
