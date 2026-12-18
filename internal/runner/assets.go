package runner

import _ "embed"

//go:embed svc.sh
var svcShContent string

//go:embed actions.runner.service.template
var serviceTemplateContent string

//go:embed hooks/job-started.sh
var jobStartedHookContent string

//go:embed hooks/job-completed.sh
var jobCompletedHookContent string

//go:embed hooks/private-loopback.sh
var privateLoopbackContent string

// JobStartedHookScript returns the embedded POSIX job-started hook script.
func JobStartedHookScript() string { return jobStartedHookContent }

// JobCompletedHookScript returns the embedded POSIX job-completed hook script
// (including safe _work-scoped /proc orphan cleanup on Linux).
func JobCompletedHookScript() string { return jobCompletedHookContent }
