package jobs

// PipelineDispatchQueue carries only the periodic dispatchers that turn durable
// pending records into work. It never carries the dispatched work itself, so a
// slow dispatcher cannot starve the pools it feeds.
const PipelineDispatchQueue = "pipeline-dispatch"

// MatchingReviewQueue carries the artist matching review refresh detector. It
// stays off the local matching pool because a refresh tick can issue provider
// requests and must not throttle local matching evaluation.
const MatchingReviewQueue = "matching-review"
