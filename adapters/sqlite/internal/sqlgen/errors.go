package sqlgen

import "errors"

var (
	errInvalidIdentifier  = errors.New("invalid identifier")
	errInvalidOperator    = errors.New("invalid operator")
	errUnsupported        = errors.New("unsupported operator")
	errInvalidOr          = errors.New("invalid _or clause: each alternative must be field=condition")
	errInvalidJoin        = errors.New("invalid join clause")
	errJoinArgs           = errors.New("invalid number of arguments in join statement")
	errMustSelectOneField = errors.New("you must select at least one field")
	errBodyEmpty          = errors.New("body is empty")
	errRepeatedColumn     = errors.New("column named more than once, ignoring case")
	errInvalidGroupFn     = errors.New("invalid group function")
	errReturningTable     = errors.New("_returning accepts * or column names, not table.*")
	errNotInsert          = errors.New("cannot parse insert")
)
