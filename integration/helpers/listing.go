package helpers

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

type ListingAnswer struct {
	Status      int
	ContentType string
	Body        []byte
}

func GetListing(t *testing.T, rawURL, token string) ListingAnswer {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return ListingAnswer{
		Status:      resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Body:        body,
	}
}

var ListingDriverText = []string{"LIKE", "escape", "json", "Error 3141", "22025", "22032"}

type ListingPair struct {
	Description string
	Base        string
	Token       string
	Path        string
	Hit, Miss   url.Values
}

func AssertReadsAsMiss(t *testing.T, p ListingPair) {
	t.Helper()
	hit := GetListing(t, p.Base+p.Path+"?"+p.Hit.Encode(), p.Token)
	miss := GetListing(t, p.Base+p.Path+"?"+p.Miss.Encode(), p.Token)
	require.Equal(t, http.StatusOK, miss.Status, p.Description+": miss status")
	require.Equal(t, miss.Status, hit.Status, p.Description+": hit body "+string(hit.Body))
	require.Equal(t, miss.ContentType, hit.ContentType, p.Description)
	var hitRows, missRows []any
	require.NoError(t, json.Unmarshal(hit.Body, &hitRows), p.Description+": hit body "+string(hit.Body))
	require.NoError(t, json.Unmarshal(miss.Body, &missRows), p.Description)
	require.Empty(t, missRows, p.Description)
	require.Equal(t, missRows, hitRows, p.Description)
	for _, word := range ListingDriverText {
		require.NotContains(t, string(hit.Body), word, p.Description)
		require.NotContains(t, string(miss.Body), word, p.Description)
	}
}
