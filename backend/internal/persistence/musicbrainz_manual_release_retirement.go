package persistence

// Each use joins the provider's exact release p/r before consulting a manual
// receipt. The receipt is history, not a provider alias: a future explicit
// rebind can make a retired key live again, never an old matching evaluation.
const musicBrainzRetiredReleaseFrom = `FROM musicbrainz_manual_release_receipt retired
	JOIN provider_release previous ON previous.provider_id=retired.provider_id
		AND previous.provider_key=retired.retired_mbid::text
	LEFT JOIN provider_local_release live ON live.provider_id=previous.provider_id
		AND live.provider_release_id=previous.id
	WHERE live.local_release_id IS NULL`
