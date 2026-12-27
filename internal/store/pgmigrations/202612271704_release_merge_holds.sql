-- Retire the old merge holds. A fresh attempt records any repair still needed.
UPDATE dossiers
SET waiting_on = 'none'
WHERE state = 'delivered' AND waiting_on = 'l3' AND (
    SELECT json_extract(e.detail_json, '$.reason_code')
    FROM audit_events e
    WHERE e.dossier_id = dossiers.id
      AND EXISTS (
          SELECT 1 FROM jsonb_array_elements(e.detail_json::jsonb -> 'changes') c(value)
          WHERE c.value ->> 'field' = 'waiting_on'
      )
    ORDER BY e.rowid DESC LIMIT 1
) IN ('merge_retry_limit', 'merge_scope_rejected', 'merge_remote_refused');

UPDATE asks
SET state = 'withdrawn', closed_at = opened_at
WHERE state = 'open' AND kind = 'product_tradeoff'
  AND (root_cause_key LIKE 'merge\_retry\_limit:%' ESCAPE '\'
    OR root_cause_key LIKE 'merge\_scope\_rejected:%' ESCAPE '\'
    OR root_cause_key LIKE 'merge\_remote\_refused:%' ESCAPE '\');

UPDATE alerts
SET state = 'resolved', resolved_at = opened_at
WHERE state = 'open' AND kind = 'notice'
  AND (root_cause_key LIKE 'merge\_retry\_limit:%' ESCAPE '\'
    OR root_cause_key LIKE 'merge\_scope\_rejected:%' ESCAPE '\'
    OR root_cause_key LIKE 'merge\_remote\_refused:%' ESCAPE '\');
