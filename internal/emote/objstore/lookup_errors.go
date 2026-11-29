package objstore

import "errors"

// IsKeyMissing reports that the key was absent from the configured stores.
func IsKeyMissing(err error) bool { return errors.Is(err, errKeyMissing) }

// IsKeyDeleted identifies an authoritative delete marker on the lookup path.
func IsKeyDeleted(err error) bool { return errors.Is(err, errKeyDeleted) }
