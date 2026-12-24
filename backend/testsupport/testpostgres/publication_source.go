//go:build integration

package testpostgres

// PublicationSourceCTE supplies a fresh observation for fixtures that exercise
// publication state independently of source selection.
const PublicationSourceCTE = `WITH fixture_variant AS (
 INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm)
 VALUES(sha256(uuid_send(gen_random_uuid())),1,now(),'sha256') RETURNING source_sha256
), fixture_probe AS (
 INSERT INTO media_probe_result(id,source_sha256,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at)
 SELECT gen_random_uuid(),source_sha256,1,1,'test','{}','{}',now() FROM fixture_variant RETURNING id,source_sha256
) `
