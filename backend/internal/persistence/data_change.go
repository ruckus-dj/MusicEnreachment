package persistence

// DataChangeChannel carries committed local read-model changes to the shared
// SSE listener. A payload is a wake-up only: it names the affected object or
// list scope, and clients re-read that scope over HTTP.
const DataChangeChannel = "melotrove_data_changed"
