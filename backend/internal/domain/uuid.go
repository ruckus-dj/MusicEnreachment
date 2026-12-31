package domain

import "github.com/google/uuid"

// ParseUUID accepts the forms supported by uuid.Parse but also checks both
// braces, which Parse skips for 38-byte inputs. Callers decide if Nil is valid.
func ParseUUID(value string) (uuid.UUID, error) {
	if len(value) == 38 {
		if err := uuid.Validate(value); err != nil {
			return uuid.Nil, err
		}
	}
	return uuid.Parse(value)
}
