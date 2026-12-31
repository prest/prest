package controllers

import (
	"net/http"
	"net/url"

	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/template"
)

const linkHeader = "Link"

func linkTo(query url.Values) string {
	return "<?" + query.Encode() + `>; rel="next"`
}

func pageNumberLink(query url.Values, maxRows int) string {
	next, ok := template.NextPage(query, config.EffectiveMaxRows(maxRows))
	if !ok {
		return ""
	}
	return linkTo(next)
}

func markNext(w http.ResponseWriter, link string) {
	if link != "" {
		w.Header().Set(linkHeader, link)
	}
}

func refuseCursor(w http.ResponseWriter, query url.Values) bool {
	if _, present, _ := template.CursorParam(query); !present {
		return false
	}
	jsonError(w, errCursorRefused.Error(), http.StatusBadRequest)
	return true
}
