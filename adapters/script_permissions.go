package adapters

import "context"

// ScriptPermissionsChecker validates custom query execution access.
type ScriptPermissionsChecker interface {
	ScriptPermissions(ctx context.Context, databaseAlias, location, name, op, userName string) bool
}
