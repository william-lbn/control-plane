-- A failed Job receipt remains readable after its Kubernetes objects are collected.
ALTER TABLE dsga_creation_supply_facts DROP CONSTRAINT dsga_creation_supply_facts_kind_check;
ALTER TABLE dsga_creation_supply_facts ADD CONSTRAINT dsga_creation_supply_facts_kind_check
 CHECK (kind IN ('collector_config','qualification_job','qualification_result','runtime_selection')
 OR kind ~ '^(qualification_retry|qualification_job_retry)_[1-9][0-9]{0,9}$'
 OR kind ~ '^qualification_failure_[0-9a-f]{64}$');
