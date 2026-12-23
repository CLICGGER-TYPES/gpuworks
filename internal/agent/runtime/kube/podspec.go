package kube

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube/kubeapi"
)

// Labels and annotations the runtime puts on its pods.
const (
	LabelManagedBy = "app.kubernetes.io/managed-by"
	LabelRole      = "gpuworks.ai/role"
	LabelNode      = "gpuworks.ai/node"
	RoleInstance   = "instance"
	RoleHold       = "hold"
	// AnnotationCards lists the card UUIDs an instance pod runs on, so a
	// restarted agent knows which borrowed cards are in use.
	AnnotationCards = "gpuworks.ai/cards"
	// AnnotationCard is the card a hold pod was given.
	AnnotationCard = "gpuworks.ai/card"
	// ContainerName is an instance pod's only container.
	ContainerName = "engine"
)

// podOptions are the parts of an instance pod that come from the node, not
// the workload.
type podOptions struct {
	Namespace    string
	NodeName     string
	RuntimeClass string // the RuntimeClass that injects NVIDIA devices; "" uses the default runtime
	// PriorityClass is the instance pod's PriorityClass (Options.PriorityClass).
	PriorityClass string
	Owner         *kubeapi.OwnerReference
	Cards         []string // card UUIDs, recorded on the pod
	// DeviceRequests are the agent's device plugin resources holding the
	// workload's --device nodes (devices.go); UncoveredDevices: some node
	// is not the plugin's, so the pod runs privileged.
	DeviceRequests   map[string]string
	UncoveredDevices bool
	// Group resolves a --group-add name on the node.
	Group func(name string) (int64, error)
	// AppArmorLoaded answers whether the node enforces the AppArmor profile
	// of that name; nil is no.
	AppArmorLoaded func(profile string) bool
	// NVIDIAVisible rewrites the cards --gpus selects (NVIDIA_VISIBLE_DEVICES)
	// into the names the node's NVIDIA runtime resolves (nvidia_cdi.go);
	// nil keeps them.
	NVIDIAVisible func(string) (nvidiaVisibility, error)
}

// dockerTranslation is what a workload's docker-style arguments amount to
// in a pod.
type dockerTranslation struct {
	Env map[string]string
	// GPUs is the card selection --gpus makes (NVIDIA_VISIBLE_DEVICES) and
	// GPUsGiven whether there is one. Only the grant passes --gpus (the
	// server refuses it in a deployment's own arguments), so the selection
	// is the platform's and the pod's environment cannot widen it.
	GPUs         string
	GPUsGiven    bool
	RuntimeClass string // from --runtime; "nvidia" means the node's NVIDIA class
	Privileged   bool
	Devices      []string // --device values, handed over by the device plugin
	Volumes      []runtime.Mount
	GroupNames   []string // --group-add names, resolved on the node
	HostIPC      bool
	HostPID      bool
	CapAdd       []string
	Groups       []int64
	ShmBytes     int64
	confinement  // from --security-opt (podspec_security.go)
	// memlock is the last memlock limit of --ulimit, nil without one.
	memlock *int64
	// Limited says the options hold an --ulimit or --security-opt.
	Limited bool
	// Unstated are the --ulimit and --security-opt options a pod cannot
	// state, as OPTION=VALUE; settle adds the ones the node decides.
	Unstated []string
}

// dockerOptionsWithValues are the translated options that take a value.
var dockerOptionsWithValues = map[string]bool{"--gpus": true, "--device": true, "--runtime": true, "--ipc": true, "--pid": true, "--ulimit": true,
	"--cap-add": true, "--shm-size": true, "--security-opt": true, "--network": true, "--net": true, "--group-add": true, "-e": true, "--env": true,
	"-v": true, "--volume": true}

// translateDockerArgs turns the docker run options a workload carries into
// pod settings. Every option the platform or a template is known to pass is
// covered; anything else is refused rather than dropped, because a pod
// silently missing an option would run differently from its docker twin.
// --ulimit and --security-opt are the exception (podspec_security.go): what a
// pod cannot state of them is left out and logged.
func translateDockerArgs(args []string) (dockerTranslation, error) {
	t := dockerTranslation{Env: map[string]string{}}
	for i := 0; i < len(args); i++ {
		opt, val, hasVal := strings.Cut(args[i], "=")
		if !strings.HasPrefix(opt, "-") {
			return t, fmt.Errorf("docker argument %q is not an option", args[i])
		}
		if dockerOptionsWithValues[opt] && !hasVal {
			if i+1 >= len(args) {
				return t, fmt.Errorf("docker option %s has no value", opt)
			}
			i++
			val = args[i]
		}
		// An environment value is the variable's, quotes included, as
		// docker run -e passes it; other values lose the quotes their
		// option's own syntax allows (--gpus '"device=1,3"').
		raw := val
		val = strings.Trim(val, `"'`)
		switch opt {
		case "--gpus":
			// The NVIDIA runtime class does what --gpus does in docker: the
			// selected host devices, renumbered from zero in the container.
			t.GPUs, t.GPUsGiven = val, true
			if devices, ok := strings.CutPrefix(val, "device="); ok {
				t.GPUs = devices
			}
			t.Env["NVIDIA_VISIBLE_DEVICES"] = t.GPUs
			if t.RuntimeClass == "" {
				t.RuntimeClass = "nvidia"
			}
		case "--runtime":
			t.RuntimeClass = val
		case "--device":
			t.Devices = append(t.Devices, val)
		case "--privileged":
			// A flag: only "=false" and its other spellings turn it off.
			on, err := strconv.ParseBool(val)
			t.Privileged = on || err != nil
		case "--ipc":
			t.HostIPC = val == "host"
		case "--pid":
			t.HostPID = val == "host"
		case "--ulimit":
			t.Limited = true
			t.addUlimit(val)
		case "--cap-add":
			t.addCapability(strings.TrimPrefix(strings.ToUpper(val), "CAP_"))
		case "--shm-size":
			n, err := parseDockerBytes(val)
			if err != nil {
				return t, err
			}
			t.ShmBytes = n
		case "--security-opt":
			t.Limited = true
			t.addSecurityOpt(val)
		case "--network", "--net":
			if val != "host" {
				return t, fmt.Errorf("docker option --network=%s cannot be expressed in a host-network pod", val)
			}
		case "--group-add":
			if g, err := strconv.ParseInt(val, 10, 64); err == nil {
				t.Groups = append(t.Groups, g)
			} else {
				t.GroupNames = append(t.GroupNames, val)
			}
		case "-v", "--volume":
			parts := strings.Split(val, ":")
			if len(parts) < 2 || len(parts) > 3 || !strings.HasPrefix(parts[0], "/") || !strings.HasPrefix(parts[1], "/") || (len(parts) == 3 && parts[2] != "ro" && parts[2] != "rw") {
				return t, fmt.Errorf("docker option --volume=%s: only HOST:CONTAINER[:ro|rw] bind mounts can be given to a pod", val)
			}
			t.Volumes = append(t.Volumes, runtime.Mount{Source: parts[0], Target: parts[1], ReadOnly: len(parts) == 3 && parts[2] == "ro"})
		case "-e", "--env":
			k, v, _ := strings.Cut(raw, "=")
			t.Env[k] = v
		default:
			return t, fmt.Errorf("docker option %s has no Kubernetes equivalent", opt)
		}
	}
	t.stateMemlock()
	return t, nil
}

func parseDockerBytes(s string) (int64, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	mult := int64(1)
	for suffix, m := range map[string]int64{"k": 1 << 10, "m": 1 << 20, "g": 1 << 30, "t": 1 << 40} {
		if strings.HasSuffix(s, suffix) || strings.HasSuffix(s, suffix+"b") {
			s = strings.TrimSuffix(strings.TrimSuffix(s, "b"), suffix)
			mult = m
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("docker size %q is not a size", s)
	}
	return n * mult, nil
}

// workloadTranslation is what a workload asks of its pod. The devices it was
// granted are translated in their docker spelling together with the options
// it carries, so a granted runtime class or toolkit request replaces the
// workload's own exactly as it does under docker.
//
// The plain runtime is the exception: a runtime class here names an object
// the cluster defines, there is none for it, and the kubelet's default
// runtime already is it. A grant of it asks nothing of the pod and replaces
// nothing.
func workloadTranslation(spec runtime.WorkloadSpec) (dockerTranslation, error) {
	if spec.Grant.RuntimeClass == runtime.PlainRuntimeClass {
		spec.Grant.RuntimeClass = ""
	}
	return translateDockerArgs(spec.DockerRunArgs())
}

// instancePod builds the pod a workload runs as.
func instancePod(spec runtime.WorkloadSpec, o podOptions) (kubeapi.Pod, error) {
	tr, err := workloadTranslation(spec)
	if err != nil {
		return kubeapi.Pod{}, err
	}
	for _, name := range tr.GroupNames {
		if o.Group == nil {
			return kubeapi.Pod{}, fmt.Errorf("docker option --group-add=%s: the node's groups cannot be read", name)
		}
		g, err := o.Group(name)
		if err != nil {
			return kubeapi.Pod{}, fmt.Errorf("docker option --group-add=%s: %w", name, err)
		}
		tr.Groups = append(tr.Groups, g)
	}
	tr.settle(o)
	if len(tr.Devices) > 0 && !tr.Privileged && len(o.DeviceRequests) == 0 {
		return kubeapi.Pod{}, errors.New("the workload needs device nodes and the agent's device plugin hands out none of them")
	}
	env := map[string]string{}
	for k, v := range tr.Env {
		env[k] = v
	}
	for k, v := range spec.GrantedEnv() {
		env[k] = v
	}
	// The grant's cards are set last, as docker appends the --gpus selection
	// after the container's own variables: a value the workload states does
	// not widen them. One that selects no card only narrows, and is kept.
	if own := env["NVIDIA_VISIBLE_DEVICES"]; tr.GPUsGiven && own != "void" && own != "none" {
		env["NVIDIA_VISIBLE_DEVICES"] = tr.GPUs
	}
	if v := env["NVIDIA_VISIBLE_DEVICES"]; tr.GPUsGiven && o.NVIDIAVisible != nil && v == tr.GPUs {
		q, err := o.NVIDIAVisible(v)
		if err != nil {
			return kubeapi.Pod{}, err
		}
		env["NVIDIA_VISIBLE_DEVICES"] = q.Devices
		if q.CUDAVisible != "" {
			// Every card is visible, so the engine's own CUDA_VISIBLE_DEVICES
			// (counted from the pod's cards) would pick the wrong ones. With
			// all of them present CUDA numbers them by PCI bus, as the host
			// does, unless the workload says otherwise.
			env["CUDA_VISIBLE_DEVICES"] = q.CUDAVisible
			if _, ok := env["CUDA_DEVICE_ORDER"]; !ok {
				env["CUDA_DEVICE_ORDER"] = "PCI_BUS_ID"
			}
		}
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	c := kubeapi.Container{
		Name: ContainerName, Image: spec.Image, ImagePullPolicy: "IfNotPresent",
		Command: spec.Entrypoint, Args: spec.Cmd,
		Resources: &kubeapi.Resources{Requests: platformRequests()},
	}
	if len(tr.Devices) > 0 && !tr.Privileged {
		c.Resources.Limits = map[string]string{}
		for r, n := range o.DeviceRequests {
			c.Resources.Requests[r], c.Resources.Limits[r] = n, n
		}
	}
	applyResourceLimits(c.Resources, spec.Resources)
	for _, k := range keys {
		c.Env = append(c.Env, kubeapi.EnvVar{Name: k, Value: env[k]})
	}
	var volumes []kubeapi.Volume
	for i, m := range append(append([]runtime.Mount(nil), spec.Mounts...), tr.Volumes...) {
		name := fmt.Sprintf("m%d", i)
		volumes = append(volumes, kubeapi.Volume{Name: name, HostPath: &kubeapi.HostPath{Path: m.Source}})
		c.VolumeMounts = append(c.VolumeMounts, kubeapi.VolumeMount{Name: name, MountPath: m.Target, ReadOnly: m.ReadOnly})
	}
	tmpfsIdx := 0
	for _, tm := range spec.Tmpfs {
		target := strings.TrimSpace(tm.Target)
		if target == "" {
			continue
		}
		name := fmt.Sprintf("tmpfs%d", tmpfsIdx)
		tmpfsIdx++
		emptyDir := &kubeapi.EmptyDir{Medium: "Memory"}
		readOnly := false
		for _, opt := range strings.Split(tm.Options, ",") {
			opt = strings.TrimSpace(opt)
			switch {
			case opt == "ro":
				readOnly = true
			case opt == "rw":
				readOnly = false
			case strings.HasPrefix(opt, "size="):
				sizeVal := strings.TrimSpace(strings.TrimPrefix(opt, "size="))
				n, err := parseDockerBytes(sizeVal)
				if err != nil {
					return kubeapi.Pod{}, fmt.Errorf("tmpfs mount %s option %s: %w", target, opt, err)
				}
				emptyDir.SizeLimit = strconv.FormatInt(n, 10)
			}
		}
		volumes = append(volumes, kubeapi.Volume{Name: name, EmptyDir: emptyDir})
		c.VolumeMounts = append(c.VolumeMounts, kubeapi.VolumeMount{Name: name, MountPath: target, ReadOnly: readOnly})
	}
	shm := spec.ShmBytes
	if tr.ShmBytes > 0 {
		shm = tr.ShmBytes
	}
	if shm > 0 && !tr.HostIPC {
		volumes = append(volumes, kubeapi.Volume{Name: "dshm", EmptyDir: &kubeapi.EmptyDir{Medium: "Memory", SizeLimit: strconv.FormatInt(shm, 10)}})
		c.VolumeMounts = append(c.VolumeMounts, kubeapi.VolumeMount{Name: "dshm", MountPath: "/dev/shm"})
	}
	c.SecurityContext = tr.securityContext()
	grace := int64(30)
	pod := kubeapi.Pod{
		APIVersion: "v1", Kind: "Pod",
		Metadata: kubeapi.ObjectMeta{
			Name: spec.Name, Namespace: o.Namespace,
			Labels: map[string]string{LabelManagedBy: "gpuworks", LabelRole: RoleInstance, LabelNode: o.NodeName},
		},
		Spec: kubeapi.PodSpec{
			NodeName: o.NodeName, RestartPolicy: "Never", HostIPC: tr.HostIPC, HostPID: tr.HostPID,
			PriorityClassName: o.PriorityClass, TerminationGracePeriodSeconds: &grace,
			Tolerations: []kubeapi.Toleration{{Operator: "Exists"}},
			Containers:  []kubeapi.Container{c}, Volumes: volumes,
		},
	}
	if spec.HostNetwork {
		pod.Spec.HostNetwork, pod.Spec.DNSPolicy = true, "ClusterFirstWithHostNet"
	}
	if rc := tr.RuntimeClass; rc != "" {
		if rc == "nvidia" {
			rc = o.RuntimeClass // the node's NVIDIA class; "" when its default runtime is NVIDIA's
		}
		if rc != "" {
			pod.Spec.RuntimeClassName = &rc
		}
	}
	if len(tr.Groups) > 0 {
		pod.Spec.SecurityContext = &kubeapi.PodSecurity{SupplementalGroups: tr.Groups}
	}
	if o.Owner != nil {
		pod.Metadata.OwnerReferences = []kubeapi.OwnerReference{*o.Owner}
	}
	annotations := map[string]string{}
	if len(o.Cards) > 0 {
		annotations[AnnotationCards] = strings.Join(o.Cards, ",")
	}
	if tr.AppArmor != nil {
		annotations[appArmorAnnotation] = appArmorAnnotationValue(*tr.AppArmor)
	}
	if len(annotations) > 0 {
		pod.Metadata.Annotations = annotations
	}
	return pod, nil
}

// podDevices are the device nodes the workload's pod must be given: none when
// it is privileged and sees them all.
func (t *dockerTranslation) podDevices() []string {
	if t.Privileged {
		return nil
	}
	return t.Devices
}
