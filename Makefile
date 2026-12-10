DB        ?= sunvolt-2026-12-08.duckdb
BCEDGE_DB ?= bcedge.duckdb
ENV_FILE  ?= tools/sunvoltarchiver/local.env
DEBUG_DB  ?= $(basename $(DB))-debugger.duckdb
CLEAN_DB  ?= $(basename $(DB))-clean.duckdb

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

.PHONY: debugger-web
debugger-web: ## Build the data debugger's web UI (embedded in the Go binary)
	cd tools/data-debugger/web && npm ci && npm run build

.PHONY: debugger-precompute
debugger-precompute: ## Build the data debugger's sidecar database: ratings, anomalies, out-of-sync ranges
	cd tools/data-debugger && go run . precompute -src $(CURDIR)/$(DB) -db $(CURDIR)/$(DEBUG_DB)

.PHONY: debugger-clean
debugger-clean: ## Build the cleaned counter dataset, applying review decisions (needs debugger-precompute first)
	cd tools/data-debugger && go run . clean -src $(CURDIR)/$(DB) -db $(CURDIR)/$(DEBUG_DB) -clean $(CURDIR)/$(CLEAN_DB)

.PHONY: debugger
debugger: debugger-web ## Serve the data debugger on http://localhost:8080
	cd tools/data-debugger && go run . serve -src $(CURDIR)/$(DB) -db $(CURDIR)/$(DEBUG_DB) -clean $(CURDIR)/$(CLEAN_DB)
