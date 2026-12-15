package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/avelino/slugify"
	"github.com/tidwall/buntdb"
)

// maxFileNameBytes is the longest file name (one path segment) the common
// file systems accept: ext4, APFS, NTFS and others cap it at 255 bytes.
const maxFileNameBytes = 255

// buntFileName returns the cache file name for a slugified key: the slug
// plus suffix when that fits in maxFileNameBytes, otherwise the hex SHA-256
// of the slug plus suffix. Keys that fit keep their existing file names; a
// digest that matches another key's file only shares the file, because
// entries inside it are stored and looked up by the full key.
func buntFileName(slug, suffix string) string {
	if len(slug)+len(suffix) <= maxFileNameBytes {
		return slug + suffix
	}
	sum := sha256.Sum256([]byte(slug))
	return hex.EncodeToString(sum[:]) + suffix
}

// BuntConnect connects to database BuntDB - used for caching
func (c *Config) BuntConnect(key string) (db *buntdb.DB, err error) {
	if key != "" {
		// each url will have its own cache,
		// this will avoid slowing down the cache base
		// it is saved in a file on the file system
		key = slugify.Slugify(key)
	}
	db, err = buntdb.Open(filepath.Join(c.StoragePath, buntFileName(key, c.SufixFile)))
	if err != nil {
		// in case of an error to open buntdb the prestd cache is forced to false
		c.Enabled = false
	}
	return
}

// BuntGet downloads the data - if any - that is in the buntdb (embedded cache database)
// using response.URL.String() as key
func (c Config) BuntGet(key string, w http.ResponseWriter) (cacheExist bool) {
	db, err := c.BuntConnect(key)
	if err != nil {
		return
	}
	cacheExist = false
	//nolint:errcheck
	db.View(func(tx *buntdb.Tx) error {
		val, err := tx.Get(key)
		if err == nil {
			cacheExist = true
			w.Header().Set("Cache-Server", "prestd")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(val))
		}
		return nil
	})
	defer db.Close()
	return
}

// BuntSet sets data as cache in buntdb (embedded cache database)
// using response.URL.String() as key
func (c Config) BuntSet(key, value string) {
	uri := strings.Split(key, "?")
	cacheRule, cacheTime := c.EndpointRules(uri[0])
	if !c.Enabled || !cacheRule {
		return
	}
	db, err := c.BuntConnect(key)
	if err != nil {
		return
	}
	//nolint:errcheck
	db.Update(func(tx *buntdb.Tx) error {
		//nolint:errcheck
		tx.Set(key, value,
			&buntdb.SetOptions{
				Expires: true,
				TTL:     time.Duration(cacheTime) * time.Minute})
		return nil
	})
	defer db.Close()
}
