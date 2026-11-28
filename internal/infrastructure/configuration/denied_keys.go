package configuration

// DeniedKeys are the config keys the runtime overlay may never set, mapped
// to the reason shown to the operator.
var DeniedKeys = map[string]string{
	"database_url":                      "Set in the config file. Needs a restart.",
	"migration_database_url":            "Set in the config file. Needs a restart.",
	"state_dir":                         "Set in the config file. Needs a restart.",
	"work_dir":                          "Set in the config file. Needs a restart.",
	"forge.type":                        "Needs a restart.",
	"forge.host":                        "Needs a restart.",
	"forge.token":                       "Needs a restart.",
	"bot_user":                          "Needs a restart.",
	"bot_email":                         "Needs a restart.",
	"org":                               "Needs a restart.",
	"memory.engine":                     "Needs a restart.",
	"capture.*":                         "Needs a restart.",
	"access.*":                          "Needs a restart.",
	"log.level":                         "Needs a restart.",
	"log.*":                             "Needs a restart.",
	"tools.mcp_servers[].headers":       "Never published. Needs a restart.",
	"containers.registry_auth":          "Needs a restart.",
	"services.*":                        "Needs a restart.",
	"nats.*":                            "Needs a restart.",
	"web.*":                             "Needs a restart.",
	"telemetry.*":                       "Needs a restart.",
	"health.*":                          "Needs a restart.",
	"bindings.encryption_key":           "Needs a restart.",
	"bindings.previous_encryption_keys": "Needs a restart.",
	"identities[]":                      "Needs a restart.",
}
