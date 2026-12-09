DB        ?= sunvolt-2026-12-08.duckdb
BCEDGE_DB ?= bcedge.duckdb
ENV_FILE  ?= tools/sunvoltarchiver/local.env

.PHONY: update-systems
update-systems: ## Refresh the system table from the Sunvolt API (no inverter data)
	set -a && . ./$(ENV_FILE) && set +a && \
		cd tools/sunvoltarchiver && go run . -systems-only -db $(CURDIR)/$(DB)

.PHONY: ingest-sunvolt
ingest-sunvolt: ## Load the Sunvolt S3 archive into inverter_data (needs AWS credentials)
	cd tools/dev-ingestor && go run . sunvolt -duckdb $(CURDIR)/$(DB) -parallel 32

.PHONY: ingest-bcedge
ingest-bcedge: ## Load the bcedge S3 archive into bcedge_telemetry (needs AWS credentials)
	cd tools/dev-ingestor && go run . bcedge -duckdb $(CURDIR)/$(BCEDGE_DB) -parallel 32
