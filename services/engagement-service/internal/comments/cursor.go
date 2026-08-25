package comments

import (
	"encoding/base64"
	"errors"
	"strings"
	"time"
)

// ErrBadCursor is returned for a cursor that cannot be decoded.
//
// Unlike a malformed *filter*, a malformed cursor is worth surfacing: silently
// restarting from page one looks to the user like the list jumped, and they
// will never work out why.
var ErrBadCursor = errors.New("malformed pagination cursor")

// encodeCursor packs the keyset position opaquely, so the encoding can change
// without breaking clients that stored one.
func encodeCursor(at time.Time, id string) string {
	raw := at.UTC().Format(time.RFC3339Nano) + "|" + id
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(cursor string) (*time.Time, string, error) {
	if cursor == "" {
		return nil, "", nil
	}

	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, "", ErrBadCursor
	}

	stamp, id, found := strings.Cut(string(decoded), "|")
	if !found || id == "" {
		return nil, "", ErrBadCursor
	}

	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return nil, "", ErrBadCursor
	}
	return &at, id, nil
}
