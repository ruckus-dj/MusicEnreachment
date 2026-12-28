package persistence

// Both generations of receipts retire the registry ID within its provider.
// Inferred inserts must check history even after writing their own live row.
const manualEntityRetirements = `(
	SELECT provider_id,entity_kind,old_provider_entity_id FROM musicbrainz_manual_entity_receipt
	UNION ALL
	SELECT provider_id,'recording'::text,old_provider_entity_id FROM recording_identity_receipt
)`

// An explicit return restores a manual owner without deleting history. A
// verified canonical redirect can then preserve that owner and its method.
// Once vacated again the key is protected by the same receipts.
const musicBrainzRetiredEntityFrom = `FROM ` + manualEntityRetirements + ` receipt
	WHERE (receipt.entity_kind<>'recording' OR NOT EXISTS (
		SELECT 1 FROM provider_local_recording live
		WHERE live.provider_id=receipt.provider_id AND live.provider_recording_id=receipt.old_provider_entity_id
			AND live.method='manual'))`
