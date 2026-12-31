package domain

// HostRole is the environment a daemon is explicitly configured to serve
// (AO_HOST_ROLE). It is set by the operator of the machine, never inferred.
type HostRole string

const (
	// HostRoleWorking is the ordinary development host. It is the default, so
	// existing installs keep their behavior unchanged.
	HostRoleWorking HostRole = "working"
	// HostRoleQAOnly marks an acceptance stand. It rejects implementation
	// tasks before any session or agent starts and serves only explicitly
	// assigned QA tasks.
	HostRoleQAOnly HostRole = "qa_only"
)

// Valid reports whether r is a known host role; empty means unset.
func (r HostRole) Valid() bool {
	return r == "" || r == HostRoleWorking || r == HostRoleQAOnly
}

// WithDefault resolves an unset role to the working host.
func (r HostRole) WithDefault() HostRole {
	if r == HostRoleQAOnly {
		return r
	}
	return HostRoleWorking
}

// TaskRole is the kind of work a task asks for. It travels with the task, so
// a host can check the assignment before starting anything.
type TaskRole string

const (
	// TaskRoleImplementation is ordinary development work and the default.
	TaskRoleImplementation TaskRole = "implementation"
	// TaskRoleQA is an explicitly assigned acceptance or control test.
	TaskRoleQA TaskRole = "qa"
)

// Valid reports whether r is a known task role; empty means unset.
func (r TaskRole) Valid() bool {
	return r == "" || r == TaskRoleImplementation || r == TaskRoleQA
}

// WithDefault resolves an unset task role to implementation work.
func (r TaskRole) WithDefault() TaskRole {
	if r == TaskRoleQA {
		return r
	}
	return TaskRoleImplementation
}
