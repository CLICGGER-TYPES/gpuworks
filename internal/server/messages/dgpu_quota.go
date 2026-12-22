package messages

// dGPU quota codes: why a deployment's dGPU quota could not be changed.
const (
	// ErrorDGPUQuotaInvalid: the requested quota is not one a slice can have
	// ({field}, {value}).
	ErrorDGPUQuotaInvalid = "DGPU_QUOTA_INVALID"
	// ErrorDGPUQuotaNotPartitioned: the deployment runs on whole cards; it
	// has no dGPU quota to change.
	ErrorDGPUQuotaNotPartitioned = "DGPU_QUOTA_NOT_PARTITIONED"
	// ErrorDGPUQuotaNotEditable: the deployment places its ranks one by one
	// ({shape}: multi_node or pd); its instances are not replaced as one.
	ErrorDGPUQuotaNotEditable = "DGPU_QUOTA_NOT_EDITABLE"
	// ErrorDGPUQuotaNoRoom: GPU {gpu} of {node} has {free_gib} GiB for the
	// deployment's slices once their claims are handed back; at the new
	// quota they need {need_gib} GiB.
	ErrorDGPUQuotaNoRoom = "DGPU_QUOTA_NO_ROOM"
)
