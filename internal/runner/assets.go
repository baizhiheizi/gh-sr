package runner

import _ "embed"

//go:embed svc.sh
var svcShContent string

//go:embed actions.runner.service.template
var serviceTemplateContent string

//go:embed agentic-runner-image/Dockerfile
var agenticRunnerDockerfile string

//go:embed agentic-runner-image/apt-packages-core.txt
var agenticRunnerAptPackagesCore string

//go:embed agentic-runner-image/entrypoint.sh
var agenticRunnerEntrypoint string

//go:embed agentic-runner-image/hooks/job-started.sh
var agenticRunnerJobStartedHook string

//go:embed agentic-runner-image/hooks/job-completed.sh
var agenticRunnerJobCompletedHook string

//go:embed agentic-runner-image/hooks/awf-service-bridge.sh
var agenticRunnerAWFServiceBridgeHook string
