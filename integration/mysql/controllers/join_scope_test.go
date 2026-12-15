package mysql_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
)

// On MySQL a schema is a database, so a _join target is `table` or
// `database.table` with the routed database. Any other qualifier is refused
// with 403 before SQL runs, whatever the table rules say. Seeds: shop.items id 1
// is "ada", shop.test7 id 1 is "gopher" / "da silva"; other.tags and
// hidden.secret exist, test7 exists only in shop.

const joinOnItems = ":tags.id:$eq:items.id"

func TestMySQLJoinTargetOutsideRoutedDatabaseIs403(t *testing.T) {
	server := helpers.ServerURL(t)
	registry := helpers.RegistryServerURL(t)
	for _, tc := range []struct {
		description string
		url         string
	}{
		{"another served database is refused: 403", server + "/shop/shop/items?_join=inner:other.tags" + joinOnItems},
		{"a database no server entry serves is refused: 403", server + "/shop/shop/items?_join=inner:hidden.secret:secret.id:$eq:items.id"},
		{"reverse direction: other routed, shop joined is refused: 403", server + "/other/other/tags?_join=inner:shop.items:items.id:$eq:tags.id"},
		{"a three-part name is refused: 403", server + "/shop/shop/items?_join=inner:shop.other.tags" + joinOnItems},
		{"alias route, foreign target is refused: 403", registry + "/store/shop/items?_join=inner:other.tags" + joinOnItems},
		{"the alias is not a qualifier, only the physical name is: 403", registry + "/store/shop/items?_join=inner:store.test7:test7.id:$eq:items.id"},
		{"a foreign target after an allowed one is still refused: 403",
			server + "/shop/shop/items?_join=inner:test7:test7.id:$eq:items.id&_join=inner:other.tags" + joinOnItems},
	} {
		// The refusal comes from the scope check, before any SQL runs.
		testutils.DoRequest(t, tc.url, nil, http.MethodGet, http.StatusForbidden, tc.description, "is not readable")
	}
}

func TestMySQLJoinTargetOutsideRoutedDatabaseWritesAre403(t *testing.T) {
	server := helpers.ServerURL(t)
	// The filter matches no row, so a write that got through would change
	// nothing; the 403 shows it never ran.
	url := server + "/shop/shop/items?name=$eq.nope&_join=inner:other.tags" + joinOnItems
	testutils.DoRequest(t, url, map[string]any{"name": "x"}, http.MethodPut, http.StatusForbidden, "PUT with a foreign join target", "is not readable")
	testutils.DoRequest(t, url, map[string]any{"name": "x"}, http.MethodPatch, http.StatusForbidden, "PATCH with a foreign join target", "is not readable")
	testutils.DoRequest(t, url, nil, http.MethodDelete, http.StatusForbidden, "DELETE with a foreign join target", "is not readable")
}

func TestMySQLJoinTargetInRoutedDatabaseIsServed(t *testing.T) {
	server := helpers.ServerURL(t)
	registry := helpers.RegistryServerURL(t)
	// Bare and physical-name-qualified targets both join in the routed database,
	// on the default server and through a registry alias. The registry serves
	// only its aliases, so /shop is not a route there.
	for _, route := range []string{server + "/shop/shop/items", registry + "/store/shop/items"} {
		for _, target := range []string{"test7", "shop.test7"} {
			testutils.DoRequest(t,
				route+"?_select=items.name,test7.surname&_join=inner:"+target+":test7.id:$eq:items.id",
				nil, http.MethodGet, http.StatusOK,
				"join "+target+" on "+route+": 200 with both rows' values", "ada", "da silva")
		}
	}
}

func TestMySQLBareJoinTargetFollowsTheRoute(t *testing.T) {
	// test7 exists only in shop. Routed to other, a bare target is looked up in
	// other, so the join is 404 rather than reaching shop.
	server := helpers.ServerURL(t)
	registry := helpers.RegistryServerURL(t)
	testutils.DoRequest(t, server+"/other/other/tags?_join=left:test7:test7.id:$eq:tags.id",
		nil, http.MethodGet, http.StatusNotFound, "bare target on other is looked up in other: 404")
	testutils.DoRequest(t, registry+"/archive/other/tags?_join=left:test7:test7.id:$eq:tags.id",
		nil, http.MethodGet, http.StatusNotFound, "same through the archive alias: 404")
}
