package controllers_test

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

const (
	requestSettingsScript = "/_QUERIES/request/settings"
	requestSettingsView   = "/prest-test/public/request_settings_view"
	requestSettingsAudit  = "/prest-test/public/request_settings_audit"
	requestSettingsUser   = "test@postgres.rest"
)

// requestSettingsRow is what the probe script and view read back from
// current_setting; a field is nil when the setting is not set.
type requestSettingsRow struct {
	Method        *string `json:"method"`
	Path          *string `json:"path"`
	Tenant        *string `json:"tenant"`
	Authorization *string `json:"authorization"`
	Username      *string `json:"username"`
}

// auditRow is a request_settings_audit row; its trigger stamps username and
// method from the settings of the request that wrote it.
type auditRow struct {
	ID       int    `json:"id"`
	Note     string `json:"note"`
	Username string `json:"username"`
	Method   string `json:"method"`
}

func stringPtr(s string) *string { return &s }

func requestSettingsHeaders(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token, "X-Tenant": "acme"}
}

// The auth service runs with PREST_PG_REQUEST_SETTINGS=true, so a script
// reads the method, path, a header and the verified claims of its own request
// through current_setting. The Authorization header itself never reaches SQL.
func TestRequestSettings_Script(t *testing.T) {
	t.Parallel()
	base := helpers.RequestSettingsServerURL(t)
	token := helpers.LoginToken(t, base, requestSettingsUser, "123456")

	var rows []requestSettingsRow
	testutils.DoRequestJSONWithHeaders(t, base+requestSettingsScript, nil, http.MethodGet,
		http.StatusOK, "RequestSettingsScript", requestSettingsHeaders(token), &rows)
	require.Equal(t, []requestSettingsRow{{
		Method:   stringPtr(http.MethodGet),
		Path:     stringPtr(requestSettingsScript),
		Tenant:   stringPtr("acme"),
		Username: stringPtr(requestSettingsUser),
	}}, rows)
}

// Without pg.request_settings nothing is set: the same script on the default
// service reads NULL for every setting.
func TestRequestSettings_OffByDefault(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	var rows []requestSettingsRow
	testutils.DoRequestJSONWithHeaders(t, base+requestSettingsScript, nil, http.MethodGet,
		http.StatusOK, "RequestSettingsOff", map[string]string{"X-Tenant": "acme"}, &rows)
	require.Equal(t, []requestSettingsRow{{}}, rows)
}

// A table route read runs in the request's settings too: the view sees the
// GET that selects it.
func TestRequestSettings_TableRead(t *testing.T) {
	t.Parallel()
	base := helpers.RequestSettingsServerURL(t)
	token := helpers.LoginToken(t, base, requestSettingsUser, "123456")

	var rows []requestSettingsRow
	testutils.DoRequestJSONWithHeaders(t, base+requestSettingsView, nil, http.MethodGet,
		http.StatusOK, "RequestSettingsView", requestSettingsHeaders(token), &rows)
	require.Equal(t, []requestSettingsRow{{
		Method:   stringPtr(http.MethodGet),
		Path:     stringPtr(requestSettingsView),
		Tenant:   stringPtr("acme"),
		Username: stringPtr(requestSettingsUser),
	}}, rows)
}

// Every write path of the table routes runs in the request's settings, so an
// audit trigger records who wrote each row and how.
func TestRequestSettings_TableWrites(t *testing.T) {
	t.Parallel()
	base := helpers.RequestSettingsServerURL(t)
	token := helpers.LoginToken(t, base, requestSettingsUser, "123456")
	headers := requestSettingsHeaders(token)
	note := helpers.UniqueName(t, "rs")
	byNote := func(n string) string { return "?note=" + url.QueryEscape("$eq."+n) }

	// POST one row. Expected: 201, stamped by the trigger with the /auth user
	// and POST, although the body names neither.
	var inserted auditRow
	testutils.DoRequestJSONWithHeaders(t, base+requestSettingsAudit, map[string]string{"note": note},
		http.MethodPost, http.StatusCreated, "RequestSettingsInsert", headers, &inserted)
	require.Equal(t, requestSettingsUser, inserted.Username)
	require.Equal(t, http.MethodPost, inserted.Method)

	// PATCH that row, then read it back. Expected: the trigger stamped PATCH.
	testutils.DoRequestWithHeaders(t, fmt.Sprintf("%s%s?id=%d", base, requestSettingsAudit, inserted.ID),
		map[string]string{"note": note + "-patched"}, http.MethodPatch, http.StatusOK,
		"RequestSettingsUpdate", headers)
	var patched []auditRow
	testutils.DoRequestJSONWithHeaders(t, base+requestSettingsAudit+byNote(note+"-patched"), nil,
		http.MethodGet, http.StatusOK, "RequestSettingsUpdated", headers, &patched)
	require.Len(t, patched, 1)
	require.Equal(t, http.MethodPatch, patched[0].Method)
	require.Equal(t, requestSettingsUser, patched[0].Username)

	// Batch insert with multi-row VALUES. Expected: every returned row stamped.
	var batch []auditRow
	testutils.DoRequestJSONWithHeaders(t, base+"/batch"+requestSettingsAudit,
		[]map[string]string{{"note": note + "-b1"}, {"note": note + "-b2"}},
		http.MethodPost, http.StatusCreated, "RequestSettingsBatchValues", headers, &batch)
	require.Len(t, batch, 2)
	for _, row := range batch {
		require.Equal(t, requestSettingsUser, row.Username)
		require.Equal(t, http.MethodPost, row.Method)
	}

	// Batch insert with COPY, which returns no rows, then read the row back.
	// Expected: COPY runs in the same settings as every other write.
	copyHeaders := map[string]string{"Prest-Batch-Method": "copy"}
	for k, v := range headers {
		copyHeaders[k] = v
	}
	testutils.DoRequestWithHeaders(t, base+"/batch"+requestSettingsAudit,
		[]map[string]string{{"note": note + "-copy"}},
		http.MethodPost, http.StatusCreated, "RequestSettingsBatchCopy", copyHeaders)
	var copied []auditRow
	testutils.DoRequestJSONWithHeaders(t, base+requestSettingsAudit+byNote(note+"-copy"), nil,
		http.MethodGet, http.StatusOK, "RequestSettingsCopied", headers, &copied)
	require.Len(t, copied, 1)
	require.Equal(t, requestSettingsUser, copied[0].Username)
	require.Equal(t, http.MethodPost, copied[0].Method)
}
