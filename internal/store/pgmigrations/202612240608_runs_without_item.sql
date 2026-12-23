-- Which runs need no item and what triggers a run is defined in internal/domain; the schema no longer
-- repeats it. A reviewer run that judges a rule has no item.
ALTER TABLE runs DROP CONSTRAINT runs_check7, DROP CONSTRAINT runs_trigger_kind_check;
