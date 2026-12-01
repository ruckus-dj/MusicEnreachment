package persistence

// MatchingLocalQueue carries matching evaluation, matching apply, and incoming
// matching reconciliation deliveries. They write local matching results rather
// than audio output, so they do not compete with the publication pool or with
// the lightweight pipeline dispatchers.
//
// The name lives here because both the service and persistence packages attach
// it to typed job arguments, while persistence cannot import the service
// package that starts a matching evaluation.
const MatchingLocalQueue = "matching-local"

// MaintenanceQueue carries background maintenance deliveries that reclaim
// durable disk state: source analysis artifact cleanup, library deletion,
// obsolete publication output cleanup, and publication source cleanup with its
// explicit retry. Keeping them in their own pool stops a slow filesystem
// removal from delaying ordinary operation dispatch.
//
// The name lives here because maintenance arguments are declared in the jobs,
// service and persistence packages, while persistence cannot import the two
// upper layers.
const MaintenanceQueue = "maintenance"
