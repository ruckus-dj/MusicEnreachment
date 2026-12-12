package provideractivity

import "fmt"

// HTTPStatusError carries only a status and a static description of the
// provider endpoint. It never includes a URL, header, or response body.
type HTTPStatusError struct {
	Description string
	Status      int
}

func (failure HTTPStatusError) Error() string {
	return fmt.Sprintf("%s %d", failure.Description, failure.Status)
}

func (failure HTTPStatusError) ProviderHTTPStatus() int { return failure.Status }

// ResponseFailure distinguishes transport and decoding outcomes while keeping
// the established safe error message. The diagnostic reader allowlists Code.
type ResponseFailure struct {
	Code    string
	Message string
	Cause   error
}

func (failure ResponseFailure) Error() string { return failure.Message }
func (failure ResponseFailure) Unwrap() error { return failure.Cause }
