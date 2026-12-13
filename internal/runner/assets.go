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
