package connection

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/prest/prest/v2/config"
)

func BuildDSN(path string, readOnly bool) (string, error) {
	if path == "" {
		return "", fmt.Errorf("%w: sqlite path is empty", config.ErrSQLiteConfig)
	}
	if strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("%w: sqlite path contains a NUL byte", config.ErrSQLiteConfig)
	}
	mode := "rw"
	if readOnly {
		mode = "ro"
	}
	query := url.Values{
		"mode":     {mode},
		"_txlock":  {"immediate"},
		"_timefmt": {"rfc3339"},
	}
	dsn := url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: query.Encode()}
	return dsn.String(), nil
}
