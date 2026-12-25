package deploy

import "fmt"

// ParamError is a launch-configuration rule that judges one request field: a
// quick_params key, quick_params_unset, the extra_args text, or a command
// override's text. Its text is
// the rule's own sentence; Key is what a form uses to put the error on the
// control the deployer edits. Callers use errors.As, never the text.
type ParamError struct {
	Key string
	Err error
}

func (e *ParamError) Error() string { return e.Err.Error() }
func (e *ParamError) Unwrap() error { return e.Err }

// Request fields a ParamError can name besides a quick_params key. The
// command overrides are named by their form controls: the request carries
// them inside container_overrides (cmd_display, entrypoint_display).
const (
	ParamFieldQuickParamsUnset     = "quick_params_unset"
	ParamFieldQuickParamsNoInherit = "quick_params_no_inherit"
	ParamFieldExtraArgs            = "extra_args"
	ParamFieldContainerCmd         = "container_cmd"
	ParamFieldContainerEntrypoint  = "container_entrypoint"
)

func paramErrorf(key, format string, args ...any) error {
	return &ParamError{Key: key, Err: fmt.Errorf(format, args...)}
}
