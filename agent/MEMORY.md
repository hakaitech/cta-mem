## CTA Memory System — Bootstrap

### How It Works
All memories are stored as `.md` files under `/mnt/hs_data/CTA/sessions/<session-id>/` and indexed in PostgreSQL (container `cta-postgres`, port 5433). Use the `cta-mem` CLI to search, index, and manage.

### CLI Reference
```bash
# Core CRUD
cta-mem index <file> --session <id>   # Index a memory file (upserts on file_path)
cta-mem get <id> [-j]                 # Full memory dump by ID
cta-mem update <id> --name/--description/--type/--tags/--session [--reembed]
cta-mem forget <id>                   # Delete by ID
cta-mem forget --file <path>          # Delete by file path
cta-mem forget --session <id> --force # Delete all memories in a session

# Search (all modes support --session, --type, --tag filters)
cta-mem search "<query>"              # Hybrid search (default)
cta-mem search "<query>" --lexical    # Full-text only
cta-mem search "<query>" --semantic   # Vector similarity only
cta-mem search "<query>" --depth      # Include full content in results
cta-mem search "<query>" --limit 10   # Limit results (default 20)

# Session JSONL ingest
cta-mem ingest <session.jsonl> [--session <id>]  # Ingest Claude Code session
  # - Parses JSONL turns → tagged <step>/<turn> text
  # - Auto-splits large sessions into parts (≤3800 bytes each)
  # - Creates parent gem for multi-part sessions (indexes children with memory-id refs)
  # - Archives JSONL to /mnt/hs_data/CTA/jsonl/
  # - Auto-embeds via Gemini

# List & Stats
cta-mem list [--type <t>] [--tag <t>] [--session <id>]
cta-mem stats [-j]                    # Counts, types, embedding coverage

# Sessions
cta-mem session-auto --json           # Auto-create next session (used by hook)
cta-mem session-close <id>            # Mark session as closed
cta-mem session-status                # Status breakdown (active/closed)
cta-mem session-summary <id> "<text>" # Set session summary column
cta-mem session-list [-j]             # List all sessions

# Embedding
cta-mem embed <id>                    # Embed single memory (Gemini or Ollama)
cta-mem embed --all                   # Batch embed all pending (Gemini: 100/call)

# Maintenance
cta-mem gc                            # Dry-run: find orphans, stale sessions, unlinked files
cta-mem gc --fix                      # Delete orphaned memories
cta-mem bulk-index <dir> --session <id> [-r]  # Index .md files (-r for recursive)
cta-mem worker [--watch]              # Background embedding worker (Ollama fallback)

# Global flags
-j, --json                            # JSON output on any command
```

### Search Modes
- **Default (hybrid)**: Combines full-text + semantic vector search via RRF fusion
- `--semantic`: Pure vector similarity (finds meaning, not just keywords)
- `--lexical`: Pure full-text (original keyword matching)
- Filters: `--session`, `--type`, `--tag` work across all modes
- `--depth`: Shows full memory content inline in results

### Embedding
- **Provider**: Gemini API (`gemini-embedding-001`, 768d) — auto-detected via `GEMINI_API_KEY` env var. Fallback: Ollama (`nomic-embed-text`). Override: `CTA_EMBED_PROVIDER=ollama|gemini`
- **Format**: Tagged text using `<step>`/`<turn>` tags (Dendrite convention):
  ```
  <step name="identity"><turn role="name">...</turn><turn role="type">...</turn></step>
  <step name="description"><turn role="trigger">...</turn></step>
  <step name="content"><turn role="knowledge">...</turn></step>
  ```
- **Batch**: `cta-mem embed --all` uses Gemini batch API (100 per call, ~3s per batch)
- Auto-queued on `cta-mem index` and `cta-mem ingest`

### Session Lifecycle
Format: `ctx-YYYYMMDD-NNN`. Status: `active` → `closed`.
1. **Auto-created on startup** via `SessionStart` hook → sets `$CTA_SESSION_ID` / `$CTA_SESSION_DIR`
2. **Update topic** when known: `docker exec cta-postgres psql -U cta -d cta_memory -c "UPDATE sessions SET topic='<topic>' WHERE id='$CTA_SESSION_ID';"`
3. **During**: Write `.md` files into `$CTA_SESSION_DIR`, index with `cta-mem index`
4. **Before exit**: Write `summary.md` in session dir, index it
5. **On Stop hook**: Bulk-indexes `.md` files → populates summary → closes sessions → ingests JSONL transcript (`cta-mem ingest`, auto-splits to parent gem + parts) → batch embeds via Gemini

### Memory File Format
```yaml
---
name: Short descriptive name
description: VERBOSE and SPECIFIC — drives search ranking (see feedback rule)
type: project|feedback|user|reference|context|analysis
---
Content...
```

---

## Critical Feedback Rules (always active)

- **Git identity per repo** — XBE repos: `Shlok Parida <shlok-parida@x-b-e.com>`. All others: `hakaitech <shlok@hakaitech.co>`. Check before first commit. → [`feedback_git_identity_rules.md`](feedback_git_identity_rules.md)
- **NEVER send Slack messages** without explicit user instruction
- **NEVER add timeout params** to `docker build` commands
- **Render CLI is READ-ONLY** — only read logs/list services. NEVER modify anything → [`feedback_render_cli_readonly.md`](feedback_render_cli_readonly.md)
- **Use Go** (not Python) for CLI tools and scripts
- **Use `~/sandbox/bin/`** for custom binaries
- **Don't pip-install playwright** — user handles it
- **Memory descriptions must be verbose, detailed, and specific** — e.g., "SAYZO deployment — chose DO App Platform" not "deployment decision" → [`feedback_memory_descriptions.md`](feedback_memory_descriptions.md)
- **Always raise PRs** — never push directly to main. All code changes go through feature branch → PR → merge, regardless of repo → [`feedback_always_raise_prs.md`](feedback_always_raise_prs.md)

## Key References

- **CTA DB**: `postgres://cta:cta_local@localhost:5433/cta_memory`
- **Session files**: `/mnt/hs_data/CTA/sessions/`
- **JSONL archive**: `/mnt/hs_data/CTA/jsonl/` (ingested Claude Code session logs)
- **CLI source**: `/mnt/hs_data/CTA/tools/cta-mem-go/` (binary symlinked to `~/sandbox/bin/cta-mem`)
- **Scheduler**: Docker container `cta-scheduler` + `cta-cron` CLI (`~/sandbox/bin/cta-cron`)
  - Jobs: `/mnt/hs_data/CTA/scheduler/jobs/*.job` | Logs: `/mnt/hs_data/CTA/scheduler/logs/`
  - `cta-cron list|add|remove|edit|run|reload|logs` — manages scheduler crontab
- **Archived CTA Brain**: `/mnt/hs_data/CTA-archive/`
- **Replicate API**: env var `REPLICATE_API_KEY`, Flux 1.1 Pro model
- **Hashnode**: Publication/series/tag IDs + publish script at `/mnt/hs_data/neuron/blog/publish.sh`
- **Visualisations**: `~/sandbox/src/visualisations/` → [`reference_visualisations_folder.md`](reference_visualisations_folder.md)

## Sub-Agent Orchestration Protocols

- **Codex CLI**: `~/.claude/agents/references/codex-orchestration.md`
- **Gemini CLI**: `~/.claude/agents/references/gemini-orchestration.md`
- Split work: non-overlapping files, <5 files per slice, CTA always reviews output

## CTA Slack Monitor

Autonomous Slack monitoring system — launches daily at 5:30 PM IST via `cta-cron`.
- **Config & scripts**: `/mnt/hs_data/CTA/monitor/` (launch script, system prompt, initial instruction, logs)
- **Cron job**: `cta-slack-monitor` → `0 12 * * *` (12:00 UTC = 5:30 PM IST)
- **tmux session**: `cta-monitor` (left pane: Claude CTA, right pane: `tail -f tracked_threads.log`)
- **Channels**: #escalations (`C07BWL3Q3FT`), #platform-status (`C0174PPR7GS`), #alerts-escalation (`C0AHNA0N3QF`), #xbe-base-team (`C086QJ4C7B5`), #dev (`C7LSF7LQ2`), Benjamin DMs (`D0AKFPKESHY`)
- **Full reference**: → [`reference_cta_slack_monitor.md`](/mnt/hs_data/CTA/sessions/ctx-20260401-003/reference_cta_slack_monitor.md)

## Active Projects

- **Dendrite v2.1** — Gem-centric agent memory for agent-xbe. Redesigned from scratch (AttnRes-inspired). Components: PG 17+pgvector on port 5434 (`dendrite-postgres`), session-tree/stree (Go ingest, `~/sandbox/src/sessiontree`), Synapse v2 (Python/FastAPI, `~/sandbox/src/dendrite/synapse/`, port 8200). Dual embeddings, Wilson reliability scoring, two-phase recall + global fallback, Gemini extraction, trigram search. Phase 1 scaffold complete, pending e2e testing. → [`dendrite-v2-architecture.md`](/mnt/hs_data/CTA/sessions/ctx-20260407-008/dendrite-v2-architecture.md), [`project_dendrite_v2_build_phase1.md`](/mnt/hs_data/CTA/sessions/ctx-20260407-008/project_dendrite_v2_build_phase1.md)
- **Lucid** (research phase for Dendrite) — Biologically-inspired memory research. ACT-R activation, competitive encoding, thought vectors. → [`project_lucid_architecture.md`](/mnt/hs_data/CTA/sessions/ctx-20260401-008/project_lucid_architecture.md)
  - Research: [`research_memory_os_landscape.md`](/mnt/hs_data/CTA/sessions/ctx-20260401-008/research_memory_os_landscape.md), [`research_retrieval_activation_models.md`](/mnt/hs_data/CTA/sessions/ctx-20260401-008/research_retrieval_activation_models.md)
- **Vortex** — Forked Arti (Tor/Rust) protocol for anonymous real-time voice comms. → [`vortex_project.md`](/mnt/hs_data/CTA/sessions/ctx-20260326-005/vortex_project.md)
- **Vortex Process Rules** → [`feedback_vortex_process.md`](/mnt/hs_data/CTA/sessions/ctx-20260326-005/feedback_vortex_process.md)
- **Vortex Changelog** → [`vortex_changelog.md`](/mnt/hs_data/CTA/sessions/ctx-20260326-005/vortex_changelog.md)
- **XBE Invoice Batch Export** — Stale vendor code root cause + admin refresh endpoint design → [`project_invoice_batch_stale_vendor_code_fix.md`](/mnt/hs_data/CTA/sessions/ctx-20260401-003/project_invoice_batch_stale_vendor_code_fix.md), [`admin_refresh_endpoint_design.md`](/mnt/hs_data/CTA/sessions/ctx-20260401-003/admin_refresh_endpoint_design.md)
- **Overseer** — First feature: driver day orphan alerts (PR #40). Triple-agent audit (CTA+Codex+Gemini), limits deep-dive, Slack incident sourcing → [`project_overseer_first_feature.md`](/mnt/hs_data/CTA/sessions/ctx-20260402-004/project_overseer_first_feature.md), [`analysis_overseer_limits_edge_cases.md`](/mnt/hs_data/CTA/sessions/ctx-20260402-004/analysis_overseer_limits_edge_cases.md)
- **nxs** — Personal command center. Go+htmx webapp, single 20MB binary on port 9800. 7 modules: vault (AES-256-GCM), TOTP (RFC 6238), tasks, docs (goldmark), cron (cta-cron bridge), monitor (Slack+GitHub SSE), agents (Codex/Gemini/Claude dispatch). Source: `/mnt/hs_data/nxs/`, DB: `nxs` on port 5433. → [`project_nexus_design.md`](/mnt/hs_data/CTA/sessions/ctx-20260407-009/project_nexus_design.md)
- **Revenue Item → Inventory Dashboard** — Link revenue item actuals to inventory estimate dashboard as inbound movements. 4 slices: FK migration, trigger callback, details clerk, summary update. → [`project_revenue_item_inventory_feature.md`](project_revenue_item_inventory_feature.md)

## User Identity

- **Shlok Parida** — `shlok-parida@x-b-e.com`. NOT Roshan Sahani (colleague). → [`user_identity.md`](user_identity.md)

## Legacy Import

29 memory files from `~/.claude/agent-memory/critical-thinking-agent/` + 6 archived context files indexed under session `legacy-import`.
