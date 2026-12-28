package persistence

// Correlated to decision d. A released parent, a permutation or a newly
// assigned track in an old gap cannot authorize an automatic transition.
const acceptedEditionBoundSQL = `EXISTS (SELECT FROM provider_local_release live
		WHERE live.local_release_id=d.release_id AND live.provider_id=d.provider_id
			AND live.provider_release_id=d.provider_release_id)
	AND NOT EXISTS (
		SELECT FROM release_track pos
		LEFT JOIN metadata_edition_track saved ON saved.decision_id=d.decision_id AND saved.position_id=pos.id
		LEFT JOIN bound_metadata_pair live ON live.position_id=pos.id AND live.provider_id=d.provider_id
			AND live.provider_release_id=d.provider_release_id
		WHERE pos.release_id=d.release_id AND (d.position_id IS NULL OR d.position_id=pos.id)
			AND saved.provider_track_id IS DISTINCT FROM live.provider_track_id)`

// Include unpublished and shadowed pairs, independently of CURRENT coverage.
// Correlated to the outer release_id on d.
const matchingEditionWitnessSQL = `SELECT jsonb_build_array(
	(SELECT jsonb_agg(to_jsonb(e) ORDER BY e.position_id) FROM metadata_edition e WHERE e.release_id=album.id),
	(SELECT jsonb_agg(to_jsonb(m) ORDER BY m.decision_id,m.position_id)
		FROM metadata_edition_track m WHERE m.release_id=album.id),
	(SELECT jsonb_agg(to_jsonb(b) ORDER BY b.provider_id)
		FROM provider_local_release b WHERE b.local_release_id=album.id),
	(SELECT jsonb_agg(jsonb_build_array(r.id,r.track_id,t.provider_id,t.binding_release_id,t.provider_track_id,
			t.method,t.decision_origin,f.decision_id,g.provider_id,g.edition_id,g.provider_track_id,
			g.output_epoch,g.generation,g.request_id,g.plan_digest) ORDER BY r.id,t.provider_id)
		FROM release_track r LEFT JOIN provider_local_track t ON t.local_track_id=r.track_id
		LEFT JOIN metadata_edition_fresh f ON f.position_id=r.id
		LEFT JOIN metadata_source_guard g ON g.position_id=r.id WHERE r.release_id=album.id))
	FROM (VALUES (d.release_id)) album(id)`

const matchingEditionGuardSQL = `EXISTS (SELECT FROM metadata_source_guard g
	JOIN release_track r ON r.id=g.position_id WHERE r.release_id=d.release_id)`
