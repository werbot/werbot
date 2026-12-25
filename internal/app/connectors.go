package app

import (
	_ "github.com/werbot/werbot/internal/connector/azure_portal"   // registers the azure_portal resource type
	_ "github.com/werbot/werbot/internal/connector/elasticsearch"  // registers the elasticsearch resource type
	_ "github.com/werbot/werbot/internal/connector/gcp_console"    // registers the gcp_console resource type
	_ "github.com/werbot/werbot/internal/connector/kubernetes"     // registers the kubernetes resource type
	_ "github.com/werbot/werbot/internal/connector/mcp"            // registers the mcp resource type
	_ "github.com/werbot/werbot/internal/connector/mongodb"        // registers the mongodb resource type
	_ "github.com/werbot/werbot/internal/connector/mysql"          // registers the mysql resource type
	_ "github.com/werbot/werbot/internal/connector/postgres"       // registers the postgres resource type
	_ "github.com/werbot/werbot/internal/connector/redis"          // registers the redis resource type
	_ "github.com/werbot/werbot/internal/connector/site"           // registers the site resource type
	_ "github.com/werbot/werbot/internal/connector/site/sitequery" // registers the site request classifier
	_ "github.com/werbot/werbot/internal/connector/ssh"            // registers the ssh resource type
	_ "github.com/werbot/werbot/internal/connector/tcp"            // registers the tcp resource type
	_ "github.com/werbot/werbot/internal/connector/telnet"         // registers the telnet resource type
	_ "github.com/werbot/werbot/internal/connector/udp"            // registers the udp resource type
	_ "github.com/werbot/werbot/internal/gateway/esconnector"      // registers the elasticsearch gateway connector
	_ "github.com/werbot/werbot/internal/gateway/kubeproxy"        // registers the kubernetes gateway connector
	_ "github.com/werbot/werbot/internal/gateway/mcpconnector"     // registers the mcp gateway connector
	_ "github.com/werbot/werbot/internal/gateway/mongoconnector"   // registers the mongodb gateway connector
	_ "github.com/werbot/werbot/internal/gateway/mysqlconnector"   // registers the mysql gateway connector
	_ "github.com/werbot/werbot/internal/gateway/pgconnector"      // registers the postgres gateway connector
	_ "github.com/werbot/werbot/internal/gateway/redisconnector"   // registers the redis gateway connector
	_ "github.com/werbot/werbot/internal/gateway/secrets/vault"    // registers the vault secrets provider
	_ "github.com/werbot/werbot/internal/gateway/siteconnector"    // registers the site gateway connector
	_ "github.com/werbot/werbot/internal/gateway/sshconnector"     // registers the ssh gateway connector
	_ "github.com/werbot/werbot/internal/gateway/tcpconnector"     // registers the tcp gateway connector
	_ "github.com/werbot/werbot/internal/gateway/telnetconnector"  // registers the telnet gateway connector
	_ "github.com/werbot/werbot/internal/gateway/udpconnector"     // registers the udp gateway connector
	_ "github.com/werbot/werbot/internal/platform/sqlclass/mysql"  // registers the mysql SQL parser
	_ "github.com/werbot/werbot/internal/platform/sqlclass/pg"     // registers the postgres SQL parser
)
