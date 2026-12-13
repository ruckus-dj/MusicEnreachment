package persistence

// CoverArtOriginalFailure holds bounded evidence, not the gallery stop reason
// or a provider error message.
type CoverArtOriginalFailure struct {
	Reason        string `json:"reason" enum:"http_deadline,http_status,network_error,cancelled,invalid_response,write_error,deadline_exceeded"`
	Stage         string `json:"stage,omitempty" enum:"http_request,processing_response"`
	HTTPStatus    *int   `json:"http_status,omitempty" minimum:"200" maximum:"599"`
	DurationMS    *int   `json:"duration_ms,omitempty" minimum:"0" maximum:"86400000"`
	DurationBasis string `json:"duration_basis,omitempty" enum:"http_exchange,response_body"`
}

// Safe drops an unknown reason or individual unproven fields before projection.
func (failure CoverArtOriginalFailure) Safe() *CoverArtOriginalFailure {
	switch failure.Reason {
	case "http_deadline", "http_status", "network_error", "cancelled", "invalid_response", "write_error", "deadline_exceeded":
	default:
		return nil
	}
	switch failure.Stage {
	case "http_request", "processing_response":
	default:
		failure.Stage = ""
	}
	if status := failure.HTTPStatus; status != nil &&
		(*status < 200 || *status >= 600 || *status >= 300 && *status < 400) {
		failure.HTTPStatus = nil
	}
	if ms := failure.DurationMS; ms == nil || *ms < 0 || *ms > 86400000 ||
		(failure.DurationBasis != "http_exchange" && failure.DurationBasis != "response_body") {
		failure.DurationMS, failure.DurationBasis = nil, ""
	}
	return &failure
}
