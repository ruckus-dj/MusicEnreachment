// Package fileversion compares the observable version of a file at a known path.
// Callers must verify the path, file type and authority separately.
package fileversion

import "time"

// NormalizeMTime converts a filesystem observation to the precision used by
// persisted file versions. It does not round to the nearest microsecond.
func NormalizeMTime(value time.Time) time.Time {
	return value.UTC().Truncate(time.Microsecond)
}

// SameMTime compares two observed times exactly at storage precision. A missing
// observation is not evidence that the file is unchanged.
func SameMTime(a, b time.Time) bool {
	a, b = NormalizeMTime(a), NormalizeMTime(b)
	return !a.IsZero() && !b.IsZero() && a.Equal(b)
}

// Same compares versions at the same path. Equal versions are not proof that
// a file was replaced: different contents can have the same size and mtime.
func Same(aSize int64, aMTime time.Time, bSize int64, bMTime time.Time) bool {
	return aSize >= 0 && aSize == bSize && SameMTime(aMTime, bMTime)
}
