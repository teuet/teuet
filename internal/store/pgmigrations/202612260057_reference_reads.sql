CREATE INDEX steers_decision_replacement ON steers(json_extract(payload_json, '$.replaces'))
WHERE scope = 'info' AND CAST(json_extract(payload_json, '$.decision') AS TEXT) IN ('1', 'true');

CREATE INDEX dossiers_confirmed_at ON dossiers(confirmed_at) WHERE confirmed_at IS NOT NULL;

CREATE INDEX dossiers_with_attempts ON dossiers(id) WHERE attempts_json <> '[]';

CREATE INDEX steers_decisions_by_dossier ON steers(dossier_id, created_at, id)
WHERE scope = 'info' AND CAST(json_extract(payload_json, '$.decision') AS TEXT) IN ('1', 'true');
