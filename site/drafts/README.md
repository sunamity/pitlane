# Pitlane landing page directions

Open either HTML file directly. Fonts and illustrations are embedded. The screenshots show the entire page at each viewport width.

| Direction | Visual approach | Desktop | Mobile |
| --- | --- | --- | --- |
| [Workbench](workbench.html) | A light technical drawing puts the machines and the optional cloud connection next to the pitch. | [1440 px](screenshots/workbench-1440.png) | [390 px](screenshots/workbench-390.png) |
| [Night Shift](night-shift.html) | A pixel landscape and serif headline lead into a walkthrough of an agent’s test run. | [1440 px](screenshots/night-shift-1440.png) | [390 px](screenshots/night-shift-390.png) |

## Product claims and sources

Both directions use the same product behavior, checked against commit `40168582`. The opening lines describe the audience’s CI bottleneck. They make no measured speed or savings claim.

| Claim | Repository evidence |
| --- | --- |
| A team can self-host a Linux server and run tests and validation commands on its own machines. | [Server](../../internal/server/main.go), [machine leases](../../internal/server/machines.go), [job execution](../../internal/agent/job.go), [example checks](../../examples/projects/node.yaml), [operations](../../docs/operations.md) |
| The CLI and MCP tool run against a checkout before a push, including uncommitted changes. The example uses the README’s web-app project and unit scope. | [CLI run](../../internal/cli/jobs.go), [jobs_run](../../internal/mcp/tools.go), [Git snapshot](../../internal/gitsnap/gitsnap.go), [quickstart](../../README.md#quickstart) |
| Pitlane looks for available capacity and prefers machines the team owns. A worker runs the configured commands in a fresh container using the project’s image. | [Scheduler](../../internal/sched/sched.go), [project spec](../../internal/api/types.go), [container creation](../../internal/agent/job.go) |
| The CLI streams logs and returns the test exit code. Agent summaries can include failing tests and a log excerpt. | [CLI follow](../../internal/cli/follow.go), [MCP results](../../internal/mcp/tools.go), [digest](../../internal/report/digest.go), [failure parsing](../../internal/report/report.go) |
| Agents can attach screenshots, videos and preview links to a PR approval in Pitlane and wait for a person’s decision. | [Attachment types and PR subjects](../../internal/api/approvals.go), [approval handling](../../internal/server/approvals.go), [MCP wait](../../internal/mcp/tools.go) |
| Each machine has CPU, memory and concurrent job budgets. Pausing stops new assignments. | [Machine CLI](../../internal/cli/machine.go), [budget and pause handlers](../../internal/server/machines.go), [scheduler eligibility](../../internal/sched/sched.go) |
| Released binaries target macOS and Linux only. With `join_url` configured, the join page offers a Windows PowerShell installer that sets up the Linux agent in WSL2. | [Release matrix](../../.github/workflows/release.yml), [invite generation](../../internal/server/machines.go), [join page](../../internal/server/joinpage/join.js), [Windows installer](../../scripts/install.ps1), [Linux and Mac installer](../../scripts/install.sh) |
| Cloud overflow is off by default. Pitlane can start Ubicloud workers if the predicted wait exceeds the configured threshold or no owned machine can run the job. Without an estimate, elapsed wait counts. | [Default configuration](../../internal/store/sqlite/cloud.go), [overflow calculation](../../internal/sched/sched.go), [provider integration](../../internal/server/cloud.go) |
| Operators can cap workers and vCPUs. For the selected provider, Pitlane favors the lowest-cost eligible size that fits the assigned jobs and removes workers after an idle period. | [Planning, sizing and idle policy](../../internal/cloud/plan.go), [Ubicloud sizes](../../internal/cloud/ubicloud/ubicloud.go), [worker lifecycle](../../internal/server/cloud.go) |
| An admin can fetch release files and issue a one-time invitation. The new machine can install and join or join with an existing binary. Examples use a placeholder server with publicly trusted TLS and a placeholder code. | [Server setup and release fetch](../../docs/operations.md), [release CLI](../../internal/cli/release.go), [admin scope](../../internal/api/ops.go), [invite and join CLI](../../internal/cli/machine.go), [generated commands](../../internal/server/machines.go), [single-use check](../../internal/store/sqlite/machines.go), [installer](../../scripts/install.sh) |
| Pitlane uses the FSL-1.1-MIT license. | [License](../../LICENSE) |

The Pitlane mark comes from the [repository logo](../../docs/assets/logo.svg). Each draft embeds the existing web UI’s Inter and Geist Mono fonts with their licenses.
