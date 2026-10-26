-- Префиксы ассетов инстанса, из которого сделан снапшот: подставляются при
-- запуске из снапшота, если в запросе их нет.
ALTER TABLE snapshots ADD COLUMN assets JSONB NOT NULL DEFAULT '[]';
