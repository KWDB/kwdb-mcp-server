package db

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"math"
	"regexp"
	"strings"

	_ "github.com/lib/pq" // PostgreSQL driver
)

// InitDB initializes database connection pool
func InitDB(connectionString string) error {
	poolMgr := GetPoolManager()
	return poolMgr.InitializePool(connectionString)
}

// GetTables retrieves all table names
func GetTables() ([]string, error) {
	return GetTablesWithContext(context.Background())
}

// GetTablesWithContext retrieves table names with context
func GetTablesWithContext(ctx context.Context) ([]string, error) {
	var tables []string

	poolMgr := GetPoolManager()
	err := poolMgr.ExecuteWithConnection(ctx, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `
			SELECT table_name 
			FROM information_schema.tables 
			WHERE table_schema = 'public'
		`)
		if err != nil {
			return fmt.Errorf("failed to query tables: %v", err)
		}
		defer rows.Close()

		for rows.Next() {
			var tableName string
			if err := rows.Scan(&tableName); err != nil {
				return fmt.Errorf("failed to scan table name: %v", err)
			}
			tables = append(tables, tableName)
		}

		return rows.Err()
	})

	return tables, err
}

// GetTableColumns retrieves table structure
func GetTableColumns(tableName string) ([]map[string]interface{}, error) {
	return GetTableColumnsWithContext(context.Background(), tableName)
}

// GetTableColumnsWithContext retrieves table structure with context
func GetTableColumnsWithContext(ctx context.Context, tableName string) ([]map[string]interface{}, error) {
	var result []map[string]interface{}

	poolMgr := GetPoolManager()
	err := poolMgr.ExecuteWithConnection(ctx, func(db *sql.DB) error {
		showColumnsQuery := fmt.Sprintf("SHOW COLUMNS FROM %s WITH COMMENT", tableName)
		rows, err := db.QueryContext(ctx, showColumnsQuery)
		if err != nil {
			return fmt.Errorf("failed to get table columns: %v", err)
		}
		defer rows.Close()

		// 获取列名
		columns, err := rows.Columns()
		if err != nil {
			return fmt.Errorf("failed to get column names: %v", err)
		}

		// 处理结果
		values := make([]interface{}, len(columns))
		valuePtrs := make([]interface{}, len(columns))

		for rows.Next() {
			// 初始化指针数组
			for i := range columns {
				valuePtrs[i] = &values[i]
			}

			// 扫描行数据
			if err := rows.Scan(valuePtrs...); err != nil {
				return fmt.Errorf("failed to scan column info: %v", err)
			}

			// 创建列信息映射
			colInfo := make(map[string]interface{})
			for i, col := range columns {
				colInfo[col] = normalizeSQLValue(values[i])
			}

			result = append(result, colInfo)
		}

		return rows.Err()
	})

	return result, err
}

// ClassifyQuery checks if a query is a read or write operation
// Returns true for write operations, false for read operations
func ClassifyQuery(query string) (bool, string) {
	// Trim and convert to lowercase
	trimmedQuery := strings.TrimSpace(strings.ToLower(query))

	// Define write operation patterns (DML and DDL)
	writePatterns := map[string]*regexp.Regexp{
		// DML operations
		"INSERT": regexp.MustCompile(`^insert\s`),
		"UPDATE": regexp.MustCompile(`^update\s`),
		"DELETE": regexp.MustCompile(`^delete\s`),
		// DDL operations
		"DROP":     regexp.MustCompile(`^drop\s`),
		"CREATE":   regexp.MustCompile(`^create\s`),
		"ALTER":    regexp.MustCompile(`^alter\s`),
		"TRUNCATE": regexp.MustCompile(`^truncate\s`),
		"GRANT":    regexp.MustCompile(`^grant\s`),
		"REVOKE":   regexp.MustCompile(`^revoke\s`),
		"COMMENT":  regexp.MustCompile(`^comment\s`),
	}

	// Check if the query matches any write operation pattern
	for opName, pattern := range writePatterns {
		if pattern.MatchString(trimmedQuery) {
			return true, opName // true means it's a write operation
		}
	}

	// If no write operation pattern matches, it's a read operation
	return false, ""
}

// ExecuteQuery executes read-only queries using connection pool
func ExecuteQuery(query string) ([]map[string]interface{}, error) {
	return ExecuteQueryWithContext(context.Background(), query)
}

// ExecuteQueryWithContext executes queries with context
func ExecuteQueryWithContext(ctx context.Context, query string) ([]map[string]interface{}, error) {
	// 检查查询类型
	isWrite, opName := ClassifyQuery(query)
	if isWrite {
		return nil, fmt.Errorf("write operation not allowed in read-query: %s", opName)
	}

	var result []map[string]interface{}

	poolMgr := GetPoolManager()
	err := poolMgr.ExecuteWithConnection(ctx, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("query execution failed: %v", err)
		}
		defer rows.Close()

		// 获取列名
		columns, err := rows.Columns()
		if err != nil {
			return fmt.Errorf("failed to get column names: %v", err)
		}

		// 处理结果集
		values := make([]interface{}, len(columns))
		valuePtrs := make([]interface{}, len(columns))

		for rows.Next() {
			// 初始化指针数组
			for i := range columns {
				valuePtrs[i] = &values[i]
			}

			// 扫描行数据
			if err := rows.Scan(valuePtrs...); err != nil {
				return fmt.Errorf("failed to scan row: %v", err)
			}

			// 创建行映射
			row := make(map[string]interface{})
			for i, col := range columns {
				row[col] = normalizeSQLValue(values[i])
			}
			result = append(result, row)
		}

		return rows.Err()
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// ExecuteWriteQuery executes write operations using connection pool
func ExecuteWriteQuery(query string) (int64, error) {
	return ExecuteWriteQueryWithContext(context.Background(), query)
}

// ExecuteWriteQueryWithContext executes write operations with context
func ExecuteWriteQueryWithContext(ctx context.Context, query string) (int64, error) {
	// 检查查询类型
	isWrite, _ := ClassifyQuery(query)
	if !isWrite {
		return 0, fmt.Errorf("not a write operation: expected INSERT, UPDATE, DELETE, CREATE, DROP, ALTER, etc")
	}

	var rowsAffected int64

	poolMgr := GetPoolManager()
	err := poolMgr.ExecuteWithConnection(ctx, func(db *sql.DB) error {
		result, err := db.ExecContext(ctx, query)
		if err != nil {
			return fmt.Errorf("write operation failed: %v", err)
		}

		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to get affected rows: %v", err)
		}

		rowsAffected = affected
		return nil
	})

	return rowsAffected, err
}

// ExecuteQueryWithURI 使用指定数据库 URI 执行只读查询。
// 该方法用于无状态多租户场景，每次调用都必须提供完整的数据库 URI。
func ExecuteQueryWithURI(ctx context.Context, connectionString, query string) ([]map[string]interface{}, error) {
	// 检查查询类型
	isWrite, opName := ClassifyQuery(query)
	if isWrite {
		return nil, fmt.Errorf("write operation not allowed in read-query: %s", opName)
	}

	var result []map[string]interface{}

	multiPoolMgr := GetMultiPoolManager()
	err := multiPoolMgr.ExecuteWithURI(ctx, connectionString, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("query execution failed: %v", err)
		}
		defer rows.Close()

		// 获取列名
		columns, err := rows.Columns()
		if err != nil {
			return fmt.Errorf("failed to get column names: %v", err)
		}

		// 处理结果集
		values := make([]interface{}, len(columns))
		valuePtrs := make([]interface{}, len(columns))

		for rows.Next() {
			// 初始化指针数组
			for i := range columns {
				valuePtrs[i] = &values[i]
			}

			// 扫描行数据
			if err := rows.Scan(valuePtrs...); err != nil {
				return fmt.Errorf("failed to scan row: %v", err)
			}

			// 创建行映射
			row := make(map[string]interface{})
			for i, col := range columns {
				row[col] = normalizeSQLValue(values[i])
			}
			result = append(result, row)
		}

		return rows.Err()
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

func normalizeSQLValue(value interface{}) interface{} {
	switch v := value.(type) {
	case []byte:
		return string(v)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
		return v
	case float32:
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil
		}
		return v
	default:
		return v
	}
}

// ExecuteWriteQueryWithURI 使用指定数据库 URI 执行写操作。
// 该方法用于无状态多租户场景，每次调用都必须提供完整的数据库 URI。
func ExecuteWriteQueryWithURI(ctx context.Context, connectionString, query string) (int64, error) {
	// 检查查询类型
	isWrite, _ := ClassifyQuery(query)
	if !isWrite {
		return 0, fmt.Errorf("not a write operation: expected INSERT, UPDATE, DELETE, CREATE, DROP, ALTER, etc")
	}

	var rowsAffected int64

	multiPoolMgr := GetMultiPoolManager()
	err := multiPoolMgr.ExecuteWithURI(ctx, connectionString, func(db *sql.DB) error {
		result, err := db.ExecContext(ctx, query)
		if err != nil {
			return fmt.Errorf("write operation failed: %v", err)
		}

		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to get affected rows: %v", err)
		}

		rowsAffected = affected
		return nil
	})

	return rowsAffected, err
}

// Close closes the connection pool
func Close() {
	poolMgr := GetPoolManager()
	_ = poolMgr.Close()

	// 同时关闭多租户场景下按 URI 创建的所有连接池
	multiPoolMgr := GetMultiPoolManager()
	multiPoolMgr.CloseAll()
}

// GetConnectionStats returns connection pool statistics
func GetConnectionStats() sql.DBStats {
	poolMgr := GetPoolManager()
	return poolMgr.GetStats()
}

// IsDefaultPoolInitialized reports whether the global default connection pool
// (initialized via InitDB/PoolManager) is available.
func IsDefaultPoolInitialized() bool {
	poolMgr := GetPoolManager()
	return poolMgr.IsInitialized()
}

// DatabaseInfo represents information about a database
type DatabaseInfo struct {
	Name       string                 `json:"name"`
	Version    string                 `json:"version"`
	EngineType string                 `json:"engine_type"`
	Comment    string                 `json:"comment"`
	Properties map[string]interface{} `json:"properties"`
}

// GetDatabaseInfoByName retrieves information about a specific database
func GetDatabaseInfoByName(dbName string) (DatabaseInfo, error) {
	return getDatabaseInfoByNameWithExecutor(context.Background(), "", dbName, false)
}

// GetDatabaseInfoByNameWithURI 使用指定数据库 URI 获取某个数据库的信息（多租户场景）。
func GetDatabaseInfoByNameWithURI(ctx context.Context, connectionString, dbName string) (DatabaseInfo, error) {
	return getDatabaseInfoByNameWithExecutor(ctx, connectionString, dbName, true)
}

// getDatabaseInfoByNameWithExecutor 共享单库/多租户实现，避免复制复杂的解析逻辑。
func getDatabaseInfoByNameWithExecutor(ctx context.Context, connectionString, dbName string, useURI bool) (DatabaseInfo, error) {
	exec := func(fn func(*sql.DB) error) error {
		if useURI {
			return GetMultiPoolManager().ExecuteWithURI(ctx, connectionString, fn)
		}
		return GetPoolManager().ExecuteWithConnection(ctx, fn)
	}

	// Query database version
	var version string
	err := exec(func(db *sql.DB) error {
		err := db.QueryRow("SELECT version()").Scan(&version)
		if err != nil {
			return fmt.Errorf("failed to get database version: %v", err)
		}
		return nil
	})
	if err != nil {
		return DatabaseInfo{}, err
	}

	// Query database engine type and comment using SHOW DATABASES
	var engineType string
	comment := "" // Initialize comment as empty string

	// Use SHOW DATABASES WITH COMMENT to get engine type and comment
	showDBQuery := `SHOW DATABASES WITH COMMENT`
	var showDBErr error
	err = exec(func(db *sql.DB) error {
		rows, err := db.Query(showDBQuery)
		if err != nil {
			showDBErr = err
			// If error, set default values but return the database name as provided
			engineType = "KaiwuDB"
			// Log the error but continue
			log.Printf("Warning: Failed to execute SHOW DATABASES WITH COMMENT: %v\n", err)
			return nil // Continue execution even on error
		}
		defer rows.Close()

		// Get column names to handle different column orders
		columns, err := rows.Columns()
		if err != nil {
			log.Printf("Warning: Failed to get column names: %v\n", err)
			engineType = "KaiwuDB"
		} else {
			// Find the index of database_name, engine_type and comment columns
			dbNameIdx := -1
			engineTypeIdx := -1
			commentIdx := -1
			for i, col := range columns {
				switch strings.ToLower(col) {
				case "database_name":
					dbNameIdx = i
				case "engine_type":
					engineTypeIdx = i
				case "comment":
					commentIdx = i
				}
			}

			if dbNameIdx == -1 || engineTypeIdx == -1 {
				log.Printf("Warning: Could not find database_name or engine_type columns in SHOW DATABASES result\n")
				engineType = "KaiwuDB"
			} else {
				// Scan through results to find the matching database
				found := false
				for rows.Next() {
					// Create a slice to hold all column values
					values := make([]interface{}, len(columns))
					valuePtrs := make([]interface{}, len(columns))
					for i := range values {
						valuePtrs[i] = &values[i]
					}

					if err := rows.Scan(valuePtrs...); err != nil {
						log.Printf("Warning: Failed to scan database row: %v\n", err)
						continue
					}

					// Extract database name and engine type from the scanned values
					var dbNameResult, engineTypeResult string
					if dbVal := values[dbNameIdx]; dbVal != nil {
						if byteVal, ok := dbVal.([]byte); ok {
							dbNameResult = string(byteVal)
						} else if strVal, ok := dbVal.(string); ok {
							dbNameResult = strVal
						}
					}

					if engineVal := values[engineTypeIdx]; engineVal != nil {
						if byteVal, ok := engineVal.([]byte); ok {
							engineTypeResult = string(byteVal)
						} else if strVal, ok := engineVal.(string); ok {
							engineTypeResult = strVal
						}
					}

					// Extract comment if available
					if commentIdx != -1 && dbNameResult == dbName {
						if commentVal := values[commentIdx]; commentVal != nil {
							if byteVal, ok := commentVal.([]byte); ok {
								comment = string(byteVal)
							} else if strVal, ok := commentVal.(string); ok {
								comment = strVal
							}
							// Handle NULL comment values
							if comment == "NULL" {
								comment = ""
							}
						}
					}

					if dbNameResult == dbName {
						engineType = engineTypeResult
						found = true
						break
					}
				}

				if !found {
					engineType = "KaiwuDB"
					log.Printf("Warning: Database %s not found in SHOW DATABASES results\n", dbName)
				}
			}
		}
		return showDBErr // Return the error from SHOW DATABASES
	})

	if err != nil {
		return DatabaseInfo{}, err
	}

	// Get additional properties
	properties := make(map[string]interface{})

	// Add database encoding
	var encoding string
	encodingQuery := `
		SELECT pg_encoding_to_char(encoding) 
		FROM pg_database 
		WHERE datname = $1
	`
	err = GetPoolManager().ExecuteWithConnection(context.Background(), func(db *sql.DB) error {
		err := db.QueryRow(encodingQuery, dbName).Scan(&encoding)
		if err == nil {
			properties["encoding"] = encoding
		}
		return err
	})
	if err != nil {
		log.Printf("Warning: Failed to get database encoding: %v\n", err)
	}

	// Add database owner
	var owner sql.NullString
	ownerQuery := `
		SELECT pg_catalog.pg_get_userbyid(d.datdba) as owner
		FROM pg_catalog.pg_database d
		WHERE d.datname = $1
	`
	err = GetPoolManager().ExecuteWithConnection(context.Background(), func(db *sql.DB) error {
		err := db.QueryRow(ownerQuery, dbName).Scan(&owner)
		if err == nil {
			if owner.Valid {
				properties["owner"] = owner.String
			} else {
				properties["owner"] = ""
			}
		}
		return err
	})
	if err != nil {
		log.Printf("Warning: Failed to get database owner: %v\n", err)
	}

	// Add database creation time information
	var creationTime sql.NullString
	timeQuery := `
		SELECT MIN(mod_time) as creation_time
		FROM kwdb_internal.tables
		WHERE database_name = $1
	`
	err = GetPoolManager().ExecuteWithConnection(context.Background(), func(db *sql.DB) error {
		err := db.QueryRow(timeQuery, dbName).Scan(&creationTime)
		if err == nil {
			if creationTime.Valid {
				properties["creation_time"] = creationTime.String
			} else {
				properties["creation_time"] = ""
			}
		} else {
			// Fallback to empty value if query fails
			properties["creation_time"] = ""
		}
		return err
	})
	if err != nil {
		log.Printf("Warning: Failed to get database creation time: %v\n", err)
	}

	// Return database info
	return DatabaseInfo{
		Name:       dbName,
		Version:    version,
		EngineType: engineType,
		Comment:    comment,
		Properties: properties,
	}, nil
}

// GetTableExampleQueries generates example queries for a specific table
func GetTableExampleQueries(tableName string) (map[string][]string, error) {
	// Verify table exists
	var exists bool
	err := GetPoolManager().ExecuteWithConnection(context.Background(), func(db *sql.DB) error {
		err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = $1)", tableName).Scan(&exists)
		if err != nil {
			return fmt.Errorf("failed to check if table exists: %v", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("table %s does not exist", tableName)
	}

	// Get table columns
	columns, err := GetTableColumns(tableName)
	if err != nil {
		return nil, fmt.Errorf("failed to get table columns: %v", err)
	}

	// Generate example queries
	examples := map[string][]string{
		"read":  generateReadExamples(tableName, columns),
		"write": generateWriteExamples(tableName, columns),
	}

	return examples, nil
}

// generateReadExamples generates example read queries for a table
func generateReadExamples(tableName string, columns []map[string]interface{}) []string {
	examples := []string{}

	// Basic SELECT
	examples = append(examples, fmt.Sprintf("SELECT * FROM %s LIMIT 10;", tableName))

	// SELECT with specific columns
	if len(columns) > 0 {
		columnNames := []string{}
		for _, col := range columns {
			if name, ok := col["column_name"].(string); ok {
				columnNames = append(columnNames, name)
				if len(columnNames) >= 3 {
					break
				}
			}
		}
		if len(columnNames) > 0 {
			examples = append(examples, fmt.Sprintf("SELECT %s FROM %s LIMIT 10;", strings.Join(columnNames, ", "), tableName))
		}
	}

	// SELECT with WHERE clause
	if len(columns) > 0 {
		for _, col := range columns {
			if name, ok := col["column_name"].(string); ok {
				dataType, _ := col["data_type"].(string)
				if strings.Contains(strings.ToLower(dataType), "int") {
					examples = append(examples, fmt.Sprintf("SELECT * FROM %s WHERE %s > 0 LIMIT 10;", tableName, name))
					break
				} else if strings.Contains(strings.ToLower(dataType), "char") || strings.Contains(strings.ToLower(dataType), "text") {
					examples = append(examples, fmt.Sprintf("SELECT * FROM %s WHERE %s LIKE 'A%%' LIMIT 10;", tableName, name))
					break
				} else if strings.Contains(strings.ToLower(dataType), "date") || strings.Contains(strings.ToLower(dataType), "time") {
					examples = append(examples, fmt.Sprintf("SELECT * FROM %s WHERE %s > NOW() - INTERVAL '1 month' LIMIT 10;", tableName, name))
					break
				}
			}
		}
	}

	// SELECT with ORDER BY
	if len(columns) > 0 {
		for _, col := range columns {
			if name, ok := col["column_name"].(string); ok {
				examples = append(examples, fmt.Sprintf("SELECT * FROM %s ORDER BY %s DESC LIMIT 10;", tableName, name))
				break
			}
		}
	}

	// SELECT with GROUP BY and aggregation
	if len(columns) > 1 {
		var groupByCol, aggregateCol string
		for _, col := range columns {
			if name, ok := col["column_name"].(string); ok {
				dataType, _ := col["data_type"].(string)
				if groupByCol == "" && (strings.Contains(strings.ToLower(dataType), "char") || strings.Contains(strings.ToLower(dataType), "text")) {
					groupByCol = name
				} else if aggregateCol == "" && strings.Contains(strings.ToLower(dataType), "int") {
					aggregateCol = name
				}
				if groupByCol != "" && aggregateCol != "" {
					break
				}
			}
		}
		if groupByCol != "" && aggregateCol != "" {
			examples = append(examples, fmt.Sprintf("SELECT %s, COUNT(*), AVG(%s) FROM %s GROUP BY %s LIMIT 10;", groupByCol, aggregateCol, tableName, groupByCol))
		}
	}

	return examples
}

// generateWriteExamples generates example write queries for a table
func generateWriteExamples(tableName string, columns []map[string]interface{}) []string {
	examples := []string{}

	// INSERT example
	if len(columns) > 0 {
		columnNames := []string{}
		valueTemplates := []string{}
		for _, col := range columns {
			if name, ok := col["column_name"].(string); ok {
				// Skip auto-increment columns
				if isIdentity, ok := col["is_identity"].(bool); ok && isIdentity {
					continue
				}
				// Skip generated columns
				if isGenerated, ok := col["is_generated"].(bool); ok && isGenerated {
					continue
				}

				columnNames = append(columnNames, name)
				dataType, _ := col["data_type"].(string)
				if strings.Contains(strings.ToLower(dataType), "int") {
					valueTemplates = append(valueTemplates, "42")
				} else if strings.Contains(strings.ToLower(dataType), "char") || strings.Contains(strings.ToLower(dataType), "text") {
					valueTemplates = append(valueTemplates, "'example_value'")
				} else if strings.Contains(strings.ToLower(dataType), "date") || strings.Contains(strings.ToLower(dataType), "time") {
					valueTemplates = append(valueTemplates, "NOW()")
				} else if strings.Contains(strings.ToLower(dataType), "bool") {
					valueTemplates = append(valueTemplates, "true")
				} else if strings.Contains(strings.ToLower(dataType), "numeric") || strings.Contains(strings.ToLower(dataType), "decimal") {
					valueTemplates = append(valueTemplates, "123.45")
				} else {
					valueTemplates = append(valueTemplates, "NULL")
				}
			}
		}
		if len(columnNames) > 0 {
			examples = append(examples, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s);", tableName, strings.Join(columnNames, ", "), strings.Join(valueTemplates, ", ")))
		}
	}

	// UPDATE example
	if len(columns) > 0 {
		var updateCol, whereCol string
		for _, col := range columns {
			if name, ok := col["column_name"].(string); ok {
				dataType, _ := col["data_type"].(string)
				if updateCol == "" && (strings.Contains(strings.ToLower(dataType), "char") || strings.Contains(strings.ToLower(dataType), "text")) {
					updateCol = name
				} else if whereCol == "" && (strings.Contains(strings.ToLower(dataType), "int") || name == "id" || strings.HasSuffix(name, "_id")) {
					whereCol = name
				}
				if updateCol != "" && whereCol != "" {
					break
				}
			}
		}
		if updateCol != "" {
			if whereCol != "" {
				examples = append(examples, fmt.Sprintf("UPDATE %s SET %s = 'new_value' WHERE %s = 1;", tableName, updateCol, whereCol))
			} else {
				examples = append(examples, fmt.Sprintf("UPDATE %s SET %s = 'new_value' LIMIT 1;", tableName, updateCol))
			}
		}
	}

	// DELETE example
	if len(columns) > 0 {
		var whereCol string
		for _, col := range columns {
			if name, ok := col["column_name"].(string); ok {
				if name == "id" || strings.HasSuffix(name, "_id") {
					whereCol = name
					break
				}
				dataType, _ := col["data_type"].(string)
				if strings.Contains(strings.ToLower(dataType), "int") {
					whereCol = name
					break
				}
			}
		}
		if whereCol != "" {
			examples = append(examples, fmt.Sprintf("DELETE FROM %s WHERE %s = 1;", tableName, whereCol))
		} else {
			examples = append(examples, fmt.Sprintf("DELETE FROM %s WHERE false; -- Add your condition here", tableName))
		}
	}

	return examples
}

// GetTablesForDatabase returns a list of all tables in the specified database
func GetTablesForDatabase(databaseName string) ([]string, error) {
	// Try different query approaches to get tables for the specified database

	// First approach: Using information_schema with table_catalog filter
	query := `
		SELECT table_name 
		FROM information_schema.tables 
		WHERE table_schema = 'public' 
		AND table_catalog = $1
		AND table_type = 'BASE TABLE'
		ORDER BY table_name
	`

	var tables []string
	var err error
	err = GetPoolManager().ExecuteWithConnection(context.Background(), func(db *sql.DB) error {
		rows, err := db.Query(query, databaseName)
		if err != nil {
			// If the first approach fails, try an alternative approach
			log.Printf("Warning: First approach to get tables for database %s failed: %v\n", databaseName, err)

			// Second approach: Try to use pg_tables
			query = `
				SELECT tablename 
				FROM pg_catalog.pg_tables 
				WHERE schemaname = 'public'
				ORDER BY tablename
			`

			// If we're querying the current database, we can use this query directly
			if databaseName == getCurrentDatabase() {
				rows, err = db.Query(query)
				if err != nil {
					return fmt.Errorf("failed to get tables for database %s: %v", databaseName, err)
				}
			} else {
				// For other databases, we might want to
				// create a temporary connection to the target database
				return fmt.Errorf("cannot list tables for database %s: not connected to this database", databaseName)
			}
		}

		defer rows.Close()

		for rows.Next() {
			var tableName string
			if err := rows.Scan(&tableName); err != nil {
				return fmt.Errorf("failed to scan table name: %v", err)
			}
			tables = append(tables, tableName)
		}

		return rows.Err()
	})

	if err != nil {
		return nil, err
	}

	return tables, nil
}

// getCurrentDatabase returns the name of the current database
func getCurrentDatabase() string {
	var dbName string
	err := GetPoolManager().ExecuteWithConnection(context.Background(), func(db *sql.DB) error {
		err := db.QueryRow("SELECT current_database()").Scan(&dbName)
		if err != nil {
			log.Printf("Warning: Failed to get current database name: %v\n", err)
			return err
		}
		return nil
	})
	if err != nil {
		return ""
	}
	return dbName
}

// GetCurrentDatabase returns the name of the current database (exported version)
func GetCurrentDatabase() string {
	return getCurrentDatabase()
}

// GetDatabases returns a list of all databases in the KaiwuDB instance
func GetDatabases() ([]string, error) {
	// Query to list all databases
	var databases []string
	var err error
	err = GetPoolManager().ExecuteWithConnection(context.Background(), func(db *sql.DB) error {
		rows, err := db.Query(`
			SELECT datname 
			FROM pg_database 
			WHERE datistemplate = false
		`)
		if err != nil {
			return fmt.Errorf("failed to list databases: %v", err)
		}
		defer rows.Close()

		for rows.Next() {
			var dbName string
			if err := rows.Scan(&dbName); err != nil {
				return fmt.Errorf("failed to scan database name: %v", err)
			}
			databases = append(databases, dbName)
		}

		return rows.Err()
	})

	if err != nil {
		return nil, err
	}

	return databases, nil
}

// ProductInfo represents information about the KWDB product
type ProductInfo struct {
	ProductName string                 `json:"product_name"`
	Description string                 `json:"description"`
	Features    []string               `json:"features"`
	VersionInfo map[string]interface{} `json:"version_info"`
}

// GetProductInfo returns information about the KWDB product
func GetProductInfo() (ProductInfo, error) {
	return getProductInfoWithExecutor(func(fn func(*sql.DB) error) error {
		return GetPoolManager().ExecuteWithConnection(context.Background(), fn)
	})
}

// GetProductInfoWithURI 使用指定数据库 URI 获取产品信息（用于无状态多租户场景）。
func GetProductInfoWithURI(ctx context.Context, connectionString string) (ProductInfo, error) {
	multiPoolMgr := GetMultiPoolManager()
	return getProductInfoWithExecutor(func(fn func(*sql.DB) error) error {
		return multiPoolMgr.ExecuteWithURI(ctx, connectionString, fn)
	})
}

// getProductInfoWithExecutor 复用 ProductInfo 的查询与解析逻辑，避免默认池与多租户实现重复代码。
func getProductInfoWithExecutor(exec func(func(*sql.DB) error) error) (ProductInfo, error) {
	// Query database version
	var versionStr string
	err := exec(func(db *sql.DB) error {
		err := db.QueryRow("SELECT version()").Scan(&versionStr)
		if err != nil {
			return fmt.Errorf("failed to get database version: %v", err)
		}
		return nil
	})
	if err != nil {
		return ProductInfo{}, err
	}

	// Parse version string
	// Example: "KaiwuDB 2.1.1 (x86_64-linux-gnu, built 2024/12/04 07:44:35, go1.16.15, gcc 13.2.0)"
	version := "unknown"
	buildDate := "unknown"
	platform := "unknown"

	// Extract version number
	if strings.Contains(versionStr, "KaiwuDB") {
		parts := strings.Split(versionStr, " ")
		if len(parts) >= 2 {
			version = parts[1]
		}
	}

	// Extract build date if available
	if strings.Contains(versionStr, "built") {
		buildInfo := versionStr
		startIdx := strings.Index(buildInfo, "built")
		if startIdx > 0 {
			buildDateStr := buildInfo[startIdx+6:]
			endIdx := strings.Index(buildDateStr, ",")
			if endIdx > 0 {
				buildDate = strings.TrimSpace(buildDateStr[:endIdx])
			}
		}
	}

	// Extract platform if available
	if strings.Contains(versionStr, "(") && strings.Contains(versionStr, ")") {
		startIdx := strings.Index(versionStr, "(")
		endIdx := strings.Index(versionStr, ",")
		if startIdx > 0 && endIdx > startIdx {
			platform = strings.TrimSpace(versionStr[startIdx+1 : endIdx])
		}
	}

	// Construct version info
	versionInfo := map[string]interface{}{
		"version":      version,
		"full_version": versionStr,
		"build_date":   buildDate,
		"platform":     platform,
		"api_version":  "v1",
	}

	// Construct product info
	productInfo := ProductInfo{
		ProductName: "KWDB (KaiwuDB)",
		Description: "Time-series database with advanced analytics capabilities",
		Features: []string{
			"Time-series data storage",
			"SQL query support",
			"High-performance analytics",
			"Scalable architecture",
		},
		VersionInfo: versionInfo,
	}

	return productInfo, nil
}

// GetTableMetadata returns the metadata of a table, including indexes, primary key, and table type
func GetTableMetadata(tableName string) (map[string]interface{}, error) {
	metadata := make(map[string]interface{})

	// Get table type and storage engine using SHOW CREATE TABLE
	var createTableSQL string
	var err error
	err = GetPoolManager().ExecuteWithConnection(context.Background(), func(db *sql.DB) error {
		query := fmt.Sprintf("SHOW CREATE TABLE %s", tableName)
		rows, err := db.Query(query)
		if err != nil {
			return fmt.Errorf("failed to get CREATE TABLE statement: %v", err)
		}
		defer rows.Close()

		// Get column names
		columns, err := rows.Columns()
		if err != nil {
			return fmt.Errorf("failed to get column names: %v", err)
		}

		// Find create_statement column index
		createColumnIndex := -1
		for i, col := range columns {
			if strings.ToLower(col) == "create_statement" {
				createColumnIndex = i
				break
			}
		}

		if createColumnIndex == -1 {
			return fmt.Errorf("create_statement column not found in SHOW CREATE TABLE result")
		}

		// Scan row data
		if rows.Next() {
			// Initialize values slice for scanning
			values := make([]interface{}, len(columns))
			valuePtrs := make([]interface{}, len(columns))
			for i := range values {
				valuePtrs[i] = &values[i]
			}

			// Scan row
			if err := rows.Scan(valuePtrs...); err != nil {
				return fmt.Errorf("failed to scan SHOW CREATE TABLE row: %v", err)
			}

			// Extract create statement
			val := values[createColumnIndex]
			if byteVal, ok := val.([]byte); ok {
				createTableSQL = string(byteVal)
			} else if strVal, ok := val.(string); ok {
				createTableSQL = strVal
			} else {
				return fmt.Errorf("unexpected type for create_statement column")
			}
		} else {
			return fmt.Errorf("no rows returned by SHOW CREATE TABLE %s", tableName)
		}

		// Determine table type and comment using SHOW TABLES WITH COMMENT
		var tableType string
		var tableComment string

		// 获取所有表的类型和注释信息
		tableTypeQuery := `SHOW TABLES WITH COMMENT`
		var showTableTypesErr error
		err = GetPoolManager().ExecuteWithConnection(context.Background(), func(db *sql.DB) error {
			rows, err := db.Query(tableTypeQuery)
			if err != nil {
				showTableTypesErr = err
				log.Printf("Warning: Failed to get table types from SHOW TABLES WITH COMMENT: %v\n", err)
				if strings.Contains(createTableSQL, "TAGS") || strings.Contains(createTableSQL, "TIME SERIES") {
					tableType = "TIME SERIES TABLE"
				} else {
					tableType = "BASE TABLE"
				}
				tableComment = "" // 设置默认空注释
				return nil        // Continue execution even on error
			}
			defer rows.Close()
			// 遍历结果找到目标表
			found := false
			var currentTable, currentType, currentComment string
			for rows.Next() {
				if err := rows.Scan(&currentTable, &currentType, &currentComment); err != nil {
					log.Printf("Warning: Error scanning table type and comment: %v\n", err)
					continue
				}
				if currentTable == tableName {
					tableType = currentType
					tableComment = currentComment
					// Handle NULL comment values
					if tableComment == "NULL" {
						tableComment = ""
					}
					found = true
					break
				}
			}
			if !found {
				// 如果在SHOW TABLES结果中没找到，使用默认推断
				if strings.Contains(createTableSQL, "TAGS") || strings.Contains(createTableSQL, "TIME SERIES") {
					tableType = "TIME SERIES TABLE"
				} else {
					tableType = "BASE TABLE"
				}
				tableComment = "" // 设置默认空注释
			}
			return showTableTypesErr // Return the error from SHOW TABLES WITH COMMENT
		})

		if err != nil {
			return err
		}

		metadata["table_type"] = tableType
		metadata["comment"] = tableComment

		// Extract partition information if available
		partitionInfo := extractPartitionInfo(createTableSQL)
		if partitionInfo != nil {
			metadata["partition_info"] = partitionInfo
		}

		// Get indexes and primary key
		indexes, primaryKey, err := GetTableIndexes(tableName, createTableSQL, tableType)
		if err != nil {
			log.Printf("Warning: Failed to get indexes for table %s: %v\n", tableName, err)
		} else {
			metadata["indexes"] = indexes
			if len(primaryKey) > 0 {
				metadata["primary_key"] = primaryKey
			}
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	return metadata, nil
}

// GetTableIndexes retrieves all indexes including primary key for a table
func GetTableIndexes(tableName string, createTableSQL string, tableType string) ([]map[string]interface{}, []string, error) {
	var indexes []map[string]interface{}
	var primaryKeyColumns []string

	// If we already have the CREATE TABLE statement, use it directly
	if createTableSQL != "" {
		var err error
		indexes, primaryKeyColumns, err = getTableIndexesFromCreateSQL(tableName, createTableSQL, tableType)
		if err == nil && len(indexes) > 0 {
			return indexes, primaryKeyColumns, nil
		}
	}

	// Otherwise, get CREATE TABLE statement and process
	if createTableSQL == "" {
		// Get the create table statement
		query := fmt.Sprintf("SHOW CREATE TABLE %s", tableName)
		err := GetPoolManager().ExecuteWithConnection(context.Background(), func(db *sql.DB) error {
			rows, err := db.Query(query)
			if err != nil {
				return fmt.Errorf("failed to get CREATE TABLE statement: %v", err)
			}
			defer rows.Close()

			// Get column names
			columns, err := rows.Columns()
			if err != nil {
				return fmt.Errorf("failed to get column names: %v", err)
			}

			// Find create_statement column index
			createColumnIndex := -1
			for i, col := range columns {
				if strings.ToLower(col) == "create_statement" {
					createColumnIndex = i
					break
				}
			}

			if createColumnIndex == -1 {
				return fmt.Errorf("create_statement column not found in SHOW CREATE TABLE result")
			}

			// Scan row data
			if rows.Next() {
				// Initialize values slice for scanning
				values := make([]interface{}, len(columns))
				valuePtrs := make([]interface{}, len(columns))
				for i := range values {
					valuePtrs[i] = &values[i]
				}

				// Scan row
				if err := rows.Scan(valuePtrs...); err != nil {
					return fmt.Errorf("failed to scan SHOW CREATE TABLE row: %v", err)
				}

				// Extract create statement
				val := values[createColumnIndex]
				if byteVal, ok := val.([]byte); ok {
					createTableSQL = string(byteVal)
				} else if strVal, ok := val.(string); ok {
					createTableSQL = strVal
				} else {
					return fmt.Errorf("unexpected type for create_statement column")
				}
			} else {
				return fmt.Errorf("no rows returned by SHOW CREATE TABLE %s", tableName)
			}

			// Determine table type if not provided
			if tableType == "" {
				if strings.Contains(createTableSQL, "TAGS") || strings.Contains(createTableSQL, "TIME SERIES") {
					tableType = "TIME SERIES TABLE"
				} else {
					tableType = "BASE TABLE"
				}
			}
			return nil
		})

		if err != nil {
			return nil, nil, err
		}

		// Process the CREATE TABLE statement
		var processErr error
		indexes, primaryKeyColumns, processErr = getTableIndexesFromCreateSQL(tableName, createTableSQL, tableType)
		if processErr != nil || len(indexes) == 0 {
			// Fallback to PostgreSQL system tables if the first method fails
			indexes, primaryKeyColumns, processErr = getTableIndexesFromSystemTables(tableName)
			if processErr != nil {
				return nil, nil, fmt.Errorf("failed to get indexes using any method: %v", processErr)
			}
		}
	}

	return indexes, primaryKeyColumns, nil
}

// getTableIndexesFromSystemTables retrieves indexes using PostgreSQL system tables
func getTableIndexesFromSystemTables(tableName string) ([]map[string]interface{}, []string, error) {
	var indexes []map[string]interface{}
	var primaryKeyColumns []string

	query := `
		SELECT
			i.relname AS index_name,
			a.attname AS column_name,
			ix.indisprimary AS is_primary,
			ix.indisunique AS is_unique,
			am.amname AS index_type
		FROM
			pg_index ix
			JOIN pg_class i ON i.oid = ix.indexrelid
			JOIN pg_class t ON t.oid = ix.indrelid
			JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = ANY(ix.indkey)
			JOIN pg_am am ON am.oid = i.relam
		WHERE
			t.relname = $1
		ORDER BY
			i.relname, a.attnum;
	`
	err := GetPoolManager().ExecuteWithConnection(context.Background(), func(db *sql.DB) error {
		rows, err := db.Query(query, tableName)
		if err != nil {
			return fmt.Errorf("failed to get indexes from system tables: %v", err)
		}
		defer rows.Close()

		// Map to group columns by index name
		indexMap := make(map[string]map[string]interface{})

		for rows.Next() {
			var indexName, columnName, indexType string
			var isPrimary, isUnique bool

			if err := rows.Scan(&indexName, &columnName, &isPrimary, &isUnique, &indexType); err != nil {
				return err
			}

			// For primary key indexes
			if isPrimary {
				primaryKeyColumns = append(primaryKeyColumns, columnName)
			}

			// Initialize the index in the map if it doesn't exist
			if _, exists := indexMap[indexName]; !exists {
				indexMap[indexName] = map[string]interface{}{
					"name":    indexName,
					"columns": []string{},
				}
				if isUnique {
					indexMap[indexName]["unique"] = true
				}
			}

			// Add column to the columns array for this index
			columns := indexMap[indexName]["columns"].([]string)
			indexMap[indexName]["columns"] = append(columns, columnName)
		}

		// Convert map to array
		indexes = make([]map[string]interface{}, 0, len(indexMap))
		for _, idx := range indexMap {
			indexes = append(indexes, idx)
		}

		return nil
	})

	if err != nil {
		return nil, nil, err
	}

	return indexes, primaryKeyColumns, nil
}

// getTableIndexesFromCreateSQL extracts index information from CREATE TABLE statement
func getTableIndexesFromCreateSQL(tableName string, createTableSQL string, tableType string) ([]map[string]interface{}, []string, error) {
	indexes := []map[string]interface{}{}
	primaryKeyColumns := []string{}

	// For time series tables, handle differently
	if tableType == "TIME SERIES TABLE" {
		// Get table columns to identify timestamp column and data types
		tableColumns, err := GetTableColumns(tableName)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get table columns: %v", err)
		}

		// For time series tables, the first column is the time index (not gtime which is usually the last column)
		if len(tableColumns) > 0 {
			firstColumn, ok := tableColumns[0]["column_name"].(string)
			if ok {
				// Add time index for the first column
				indexes = append(indexes, map[string]interface{}{
					"name":    "time index",
					"columns": []string{firstColumn},
				})
			}
		}

		// Extract PRIMARY TAGS
		primaryTagsRegex := regexp.MustCompile(`PRIMARY\s+TAGS\s*\(\s*([^)]+)\s*\)`)
		primaryTagsMatch := primaryTagsRegex.FindStringSubmatch(createTableSQL)
		if len(primaryTagsMatch) > 1 {
			// Extract tag columns
			tagsStr := primaryTagsMatch[1]
			tags := []string{}
			for _, tag := range strings.Split(tagsStr, ",") {
				tag = strings.TrimSpace(tag)
				tag = strings.Trim(tag, "`\"'")
				tags = append(tags, tag)
			}

			primaryKeyColumns = tags

			// Add primary key index for the tags
			indexes = append(indexes, map[string]interface{}{
				"name":    "primary tag",
				"columns": tags,
			})
		}

		// Extract all tag columns from TAGS section
		tagsRegex := regexp.MustCompile(`TAGS\s*\(\s*(.*?)\s*\)`)
		tagsMatch := tagsRegex.FindStringSubmatch(createTableSQL)
		if len(tagsMatch) > 1 {
			// Parse tag columns from the TAGS(...) section
			tagColumnDefs := tagsMatch[1]

			// Define regex to match column definitions: name type [constraints]
			columnDefRegex := regexp.MustCompile(`\s*(\w+)\s+[^,]+`)
			columnMatches := columnDefRegex.FindAllStringSubmatch(tagColumnDefs, -1)

			for _, match := range columnMatches {
				if len(match) > 1 {
					columnName := match[1]
					// Skip if this is already in the primary key
					found := false
					for _, primaryCol := range primaryKeyColumns {
						if primaryCol == columnName {
							found = true
							break
						}
					}

					if !found {
						// Add individual index for each tag column
						indexes = append(indexes, map[string]interface{}{
							"name":    "tag",
							"columns": []string{columnName},
						})
					}
				}
			}
		}
	} else {
		// Traditional table - extract PRIMARY KEY
		primaryKeyRegex := regexp.MustCompile(`PRIMARY\s+TAGS\s*\(\s*([^)]+)\s*\)`)
		primaryKeyMatch := primaryKeyRegex.FindStringSubmatch(createTableSQL)
		if len(primaryKeyMatch) > 1 {
			// Extract columns from primary key definition
			columnsStr := primaryKeyMatch[1]
			columns := []string{}
			for _, col := range strings.Split(columnsStr, ",") {
				col = strings.TrimSpace(col)
				// Remove backticks or quotes if present
				col = strings.Trim(col, "`\"'")
				columns = append(columns, col)
			}

			primaryKeyColumns = columns

			// Add primary key to indexes
			indexes = append(indexes, map[string]interface{}{
				"name":    "primary key",
				"columns": columns,
			})
		}

		// Extract other indexes (KEY, UNIQUE KEY, INDEX, etc.)
		indexRegex := regexp.MustCompile(`(UNIQUE\s+)?(?:KEY|INDEX)\s+(\S+)\s*\(([^)]+)\)(?:\s+(?:USING\s+(\S+)))?`)
		indexMatches := indexRegex.FindAllStringSubmatch(createTableSQL, -1)

		for _, match := range indexMatches {
			isUnique := match[1] != ""
			indexName := strings.Trim(match[2], "`\"'")
			columnsStr := match[3]

			columns := []string{}
			for _, col := range strings.Split(columnsStr, ",") {
				col = strings.TrimSpace(col)
				// Handle cases like `column`(10) for partial indexes
				if strings.Contains(col, "(") {
					col = col[:strings.Index(col, "(")]
				}
				// Remove backticks or quotes
				col = strings.Trim(col, "`\"'")
				columns = append(columns, col)
			}

			indexInfo := map[string]interface{}{
				"name":    indexName,
				"columns": columns,
			}

			if isUnique {
				indexInfo["unique"] = true
			}

			indexes = append(indexes, indexInfo)
		}
	}

	return indexes, primaryKeyColumns, nil
}

// extractPartitionInfo extracts partition information from CREATE TABLE statement
func extractPartitionInfo(createTableSQL string) map[string]interface{} {
	// Check if table is partitioned
	if !strings.Contains(strings.ToUpper(createTableSQL), "PARTITION BY") {
		return nil
	}

	partitionInfo := make(map[string]interface{})

	// Extract partition type (RANGE, LIST, HASH, etc.)
	partitionTypeRegex := regexp.MustCompile(`PARTITION BY (\w+)\s*\(([^)]+)\)`)
	typeMatch := partitionTypeRegex.FindStringSubmatch(createTableSQL)
	if len(typeMatch) > 2 {
		partitionType := strings.ToUpper(typeMatch[1])
		partitionKey := strings.Trim(typeMatch[2], "`\"' ")

		partitionInfo["type"] = partitionType
		partitionInfo["key"] = partitionKey
	}

	// Extract partition interval for time series data
	if strings.Contains(strings.ToUpper(createTableSQL), "INTERVAL") {
		intervalRegex := regexp.MustCompile(`INTERVAL\s+(['"]?)([^'"]+)(['"]?)`)
		intervalMatch := intervalRegex.FindStringSubmatch(createTableSQL)
		if len(intervalMatch) > 2 {
			partitionInfo["interval"] = intervalMatch[2]
		}
	}

	return partitionInfo
}
