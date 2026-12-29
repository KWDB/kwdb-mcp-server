package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/db"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/netguard"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Seams for the target-aware database lookups used by resource handlers.
// Tests may replace them with canned results that inspect ctxutil.Target.
var (
	resourceGetProductInfo         = db.GetProductInfoWithContext
	resourceGetDatabaseInfoByName  = db.GetDatabaseInfoByNameWithContext
	resourceGetTableColumns        = db.GetTableColumnsWithContext
	resourceGetTableMetadata       = db.GetTableMetadataWithContext
	resourceGetTableExampleQueries = db.GetTableExampleQueriesWithContext
)

// requireDBTarget rejects DB-backed resource reads that do not carry an
// approved request-scoped database target. Missing targets are never
// satisfied from raw headers, a default pool, or process-wide configuration.
func requireDBTarget(ctx context.Context) error {
	target := ctxutil.Target(ctx)
	if target == nil || target.DSN == "" {
		return fmt.Errorf("missing database target: an approved database target is required for this request")
	}
	return nil
}

// RegisterStaticResources registers static resources. Product information is
// the only concrete resource; it is backed by the request-scoped database
// target when read.
func RegisterStaticResources(s *server.MCPServer) {
	RegisterStaticResourcesWithAllowlist(s, nil)
}

// RegisterStaticResourcesWithAllowlist keeps the historical registration
// signature. Targets are pre-validated by the transport layer and bound to the
// request context, so the allowlist parameter is not consulted here.
func RegisterStaticResourcesWithAllowlist(s *server.MCPServer, _ *netguard.Allowlist) {
	// Register KWDB product info resource
	registerKWDBProductInfo(s)
}

// RegisterDynamicResourceTemplates registers the stable resource templates.
func RegisterDynamicResourceTemplates(s *server.MCPServer) {
	RegisterDynamicResourceTemplatesWithAllowlist(s, nil)
}

// RegisterDynamicResourceTemplatesWithAllowlist registers only stable entries
// and resource templates. It never performs database discovery at startup:
// the resource directory is identical for every request and works with zero
// configured data sources. Concrete database and table data is resolved
// lazily per read using the request-scoped database target.
func RegisterDynamicResourceTemplatesWithAllowlist(s *server.MCPServer, allowlist *netguard.Allowlist) {
	// Always register template resources first
	registerDBInfoResourceTemplate(s, allowlist)
	registerTableResourceTemplate(s)
}

// RegisterResources maintains compatibility but switches to lazy loading
func RegisterResources(s *server.MCPServer) error {
	return RegisterResourcesWithAllowlist(s, nil)
}

// RegisterResourcesWithAllowlist registers all resources. The allowlist
// parameter is retained for registration compatibility; target authorization
// happens before the request reaches these handlers.
func RegisterResourcesWithAllowlist(s *server.MCPServer, allowlist *netguard.Allowlist) error {
	RegisterStaticResourcesWithAllowlist(s, allowlist)
	RegisterDynamicResourceTemplatesWithAllowlist(s, allowlist)
	return nil
}

// registerKWDBProductInfo registers information about the KWDB product as a whole
func registerKWDBProductInfo(s *server.MCPServer) {

	fixedURI := "kwdb://product_info"

	// Create KWDB product info resource
	kwdbInfoResource := mcp.NewResource(
		fixedURI,
		"KWDB (KaiwuDB) Product Information",
		mcp.WithResourceDescription("General information about the KWDB (KaiwuDB) product, version, and capabilities"),
		mcp.WithMIMEType("application/json"),
	)

	// Add KWDB product info resource handler
	s.AddResource(kwdbInfoResource, func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		// Product information is read from the database target bound to this
		// request. Never fall back to a default connection.
		if err := requireDBTarget(ctx); err != nil {
			return nil, fmt.Errorf("failed to retrieve KWDB product information: %w", err)
		}

		dbProductInfo, err := resourceGetProductInfo(ctx)
		if err != nil {
			// Return error directly instead of wrapping in JSON content
			return nil, fmt.Errorf("failed to retrieve KWDB product information: %w", err)
		}

		// Convert to JSON string
		infoJSON, err := json.MarshalIndent(dbProductInfo, "", "  ")
		if err != nil {
			// Return error directly instead of wrapping in JSON content
			return nil, fmt.Errorf("failed to marshal KWDB product information: %v", err)
		}

		// Return product info as JSON
		return []mcp.ResourceContents{
			mcp.TextResourceContents{
				URI:      fixedURI,
				MIMEType: "application/json",
				Text:     string(infoJSON),
			},
		}, nil
	})
}

// 添加辅助函数，用于从URI中提取参数
func extractParamFromURI(uri, template string, paramName string) (string, error) {
	// 构建用于匹配的正则表达式
	pattern := template
	// 转义正则表达式中的特殊字符
	pattern = regexp.QuoteMeta(pattern)
	// 将模板中的参数替换为捕获组
	paramPattern := fmt.Sprintf(`\\\{%s\\\}`, paramName)
	pattern = regexp.MustCompile(paramPattern).
		ReplaceAllString(pattern, `([^/]+)`)
	pattern = "^" + pattern + "$"

	// 使用正则表达式提取参数
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid URI template: %v", err)
	}

	matches := re.FindStringSubmatch(uri)
	if len(matches) < 2 {
		return "", fmt.Errorf("URI does not match template")
	}

	// 返回提取的参数值
	return matches[1], nil
}

// registerDBInfoResourceTemplate registers the database info resource template
func registerDBInfoResourceTemplate(s *server.MCPServer, _ *netguard.Allowlist) {
	// 模板 URI
	templateURI := "kwdb://db_info/{database_name}"

	// Create database info resource template
	dbInfoResource := mcp.NewResourceTemplate(
		templateURI,
		"KWDB (KaiwuDB) Database Information",
		mcp.WithTemplateDescription("Information about a specific KWDB (KaiwuDB) database, including properties and tables"),
		mcp.WithTemplateMIMEType("application/json"),
	)

	// Add database info resource handler
	s.AddResourceTemplate(dbInfoResource, func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		// 使用请求 URI 或默认模板 URI
		uri := request.Params.URI
		if uri == "" {
			// 如果请求中 URI 为空，返回错误
			return nil, fmt.Errorf("cannot process database info template without a specific database name")
		}

		// 使用辅助函数提取数据库名称
		dbName, extractErr := extractParamFromURI(uri, templateURI, "database_name")
		if extractErr != nil {
			// 返回错误如果 URI 格式无效
			return nil, fmt.Errorf("invalid URI format for database info: %v", extractErr)
		}

		// Database metadata is read from the database target bound to this
		// request. Never fall back to a default connection.
		if err := requireDBTarget(ctx); err != nil {
			return nil, fmt.Errorf("failed to retrieve database information for '%s': %w", dbName, err)
		}

		dbInfo, err := resourceGetDatabaseInfoByName(ctx, dbName)
		if err != nil {
			// Return error directly instead of wrapping in JSON content
			return nil, fmt.Errorf("failed to retrieve database information for '%s': %w", dbName, err)
		}

		// Convert to JSON string
		dbInfoJSON, err := json.MarshalIndent(dbInfo, "", "  ")
		if err != nil {
			// Return error directly instead of wrapping in JSON content
			return nil, fmt.Errorf("failed to marshal database information for '%s': %v", dbName, err)
		}

		// Return database info as JSON
		return []mcp.ResourceContents{
			mcp.TextResourceContents{
				URI:      uri,
				MIMEType: "application/json",
				Text:     string(dbInfoJSON),
			},
		}, nil
	})
}

// registerTableResourceTemplate 注册表资源模板
func registerTableResourceTemplate(s *server.MCPServer) {
	// 模板 URI
	templateURI := "kwdb://table/{table_name}"

	// Create table resource template
	tableResourceTemplate := mcp.NewResourceTemplate(
		templateURI,
		"Table Schema",
		mcp.WithTemplateDescription("Schema of a specific table in KWDB (KaiwuDB)"),
		mcp.WithTemplateMIMEType("application/json"),
	)

	// Add table resource handler with lazy loading
	s.AddResourceTemplate(tableResourceTemplate, func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		// 从URI提取表名
		uri := request.Params.URI
		if uri == "" {
			return nil, fmt.Errorf("cannot process table template without a specific table name")
		}

		tableName, err := extractParamFromURI(uri, templateURI, "table_name")
		if err != nil {
			return nil, fmt.Errorf("invalid URI format for table resource: %v", err)
		}

		// Every lookup below reads from the same request-scoped database
		// target. Never fall back to a default connection.
		if err := requireDBTarget(ctx); err != nil {
			return nil, fmt.Errorf("failed to get table schema for '%s': %w", tableName, err)
		}

		// 延迟加载：在调用时才获取表结构
		tableInfo, err := resourceGetTableColumns(ctx, tableName)
		if err != nil {
			return nil, fmt.Errorf("failed to get table schema for '%s': %w", tableName, err)
		}

		// Get table metadata including indexes and primary key
		tableMetadata, err := resourceGetTableMetadata(ctx, tableName)
		if err != nil {
			// Continue without metadata; the schema itself is still useful.
			tableMetadata = map[string]interface{}{}
		}

		// Get example queries from the database
		exampleQueries, err := resourceGetTableExampleQueries(ctx, tableName)
		if err != nil {
			// Continue without examples.
			exampleQueries = map[string][]string{
				"read":  {},
				"write": {},
			}
		}

		// Standardized response
		response := map[string]interface{}{
			"status": "success",
			"type":   "table_schema",
			"data": map[string]interface{}{
				"table_name":            tableName,
				"columns":               tableInfo,
				"read_example_queries":  exampleQueries["read"],
				"write_example_queries": exampleQueries["write"],
			},
			"error": nil,
		}

		// Add metadata to the response
		if tableMetadata != nil {
			dataMap := response["data"].(map[string]interface{})

			// Add table_type if available
			if tableType, ok := tableMetadata["table_type"]; ok {
				dataMap["table_type"] = tableType
			}

			// Add comment if available
			if comment, ok := tableMetadata["comment"]; ok {
				dataMap["comment"] = comment
			}

			// Add storage_engine if available
			if storageEngine, ok := tableMetadata["storage_engine"]; ok {
				dataMap["storage_engine"] = storageEngine
			}

			// Add primary_key if available
			if primaryKey, ok := tableMetadata["primary_key"]; ok {
				dataMap["primary_key"] = primaryKey
			}

			// Add indexes if available
			if indexes, ok := tableMetadata["indexes"]; ok {
				dataMap["indexes"] = indexes
			}

			// Add partition_info if available
			if partitionInfo, ok := tableMetadata["partition_info"]; ok {
				dataMap["partition_info"] = partitionInfo
			}
		}

		// Convert table schema to JSON
		schemaJSON, err := json.MarshalIndent(response, "", "  ")
		if err != nil {
			// Return error directly instead of wrapping in JSON content
			return nil, fmt.Errorf("failed to serialize table schema for '%s': %v", tableName, err)
		}

		return []mcp.ResourceContents{
			mcp.TextResourceContents{
				URI:      uri,
				MIMEType: "application/json",
				Text:     string(schemaJSON),
			},
		}, nil
	})
}
