package controller

import (
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	utilversion "k8s.io/apimachinery/pkg/util/version"

	nanookv1 "github.com/polars-inc/polars-k8s-operator/api/v1"
)

const (
	appName = "polars"

	defaultDistRepository    = "polarsinc/polars-nanook-compute"
	defaultRuntimeRepository = "python"
	defaultRuntimeTag        = "3.13.9-slim-bookworm"
	defaultPolarsExtras      = "cloudpickle"

	releaseDataVolumeName     = "release-data"
	releaseDataMountPath      = "/emptydir"
	releaseDataImageSubPath   = "opt"
	tmpDataVolumeName         = "tmp-data"
	requirementsVolumeName    = "requirements-data"
	requirementsMountPath     = "/requirements"
	requirementsPath          = requirementsMountPath + "/requirements.txt"
	enterpriseLicenseVolume   = "license"
	enterpriseLicenseMountDir = "/mnt/license/"
	enterpriseLicensePath     = "/mnt/license/license.json"

	defaultHeartBeatInterval = "5s"
	defaultCheckpointPeriod  = "20m"
	defaultMetricsBytesTotal = int64(104857600)
)

// resolveClusterID returns the configured cluster ID or the
// "<namespace>/<name>" default.
func resolveClusterID(cluster *nanookv1.PolarsNanookCluster) string {
	if cluster.Spec.ClusterID != "" {
		return cluster.Spec.ClusterID
	}
	return fmt.Sprintf("%s/%s", cluster.Namespace, cluster.Name)
}

// resolveLogLevel returns the configured log level, defaulting to "info".
func resolveLogLevel(cluster *nanookv1.PolarsNanookCluster) string {
	if cluster.Spec.LogLevel != nil {
		return string(*cluster.Spec.LogLevel)
	}
	return "info"
}

// hostMetricsDisabled reports whether host metrics collection was explicitly
// disabled. Mirrors the chart's disableHostMetrics: absent means enabled, and
// the env var this drives is only ever set to signal "disabled".
func hostMetricsDisabled(cluster *nanookv1.PolarsNanookCluster) bool {
	hm := cluster.Spec.HostMetrics
	return hm != nil && !hm.Enabled
}

// distTag returns the composed runtime's dist tag, falling back to
// spec.version, or "" when no runtime is configured.
func distTag(cluster *nanookv1.PolarsNanookCluster) string {
	if cluster.Spec.Runtime == nil {
		return ""
	}
	if dist := cluster.Spec.Runtime.Composed.Dist; dist != nil && dist.Tag != "" {
		return dist.Tag
	}
	return cluster.Spec.Version
}

// minSupportedVersion is the oldest Polars on-premises release this operator
// can manage.
var minSupportedVersion = utilversion.MustParseSemantic("0.7.1")

// 0.8.0 is where cublet gained [license.cloud]; older releases reject the
// unknown section instead of ignoring it.
var minCloudLicenseVersion = utilversion.MustParseSemantic("0.8.0")

// 0.8.4 is the first release with both default_workers_per_query, which
// cublet requires with autoscaling, and an autoscaler that reads an unset
// maxReplicas as unbounded.
var minAutoscalingVersion = utilversion.MustParseSemantic("0.8.4")

// 0.9.0 moved cluster_mode from [observatory] to the top level. Newer
// releases silently ignore the old key and fall back to bare metal.
var minTopLevelClusterModeVersion = utilversion.MustParseSemantic("0.9.0")

// 0.9.0 is the first release whose Polars reads POLARS_OOMKILL_THRESHOLD_MB;
// older releases ignore it.
var minOOMKillThresholdVersion = utilversion.MustParseSemantic("0.9.0")

var minNanookEnvPrefixVersion = utilversion.MustParseSemantic("0.10.0")

func cubletEnvPrefix(cluster *nanookv1.PolarsNanookCluster) string {
	if versionAtLeast(cluster, minNanookEnvPrefixVersion) {
		return "NANOOK"
	}
	return "PC_CUBLET"
}

// parseClusterVersion parses spec.version, returning nil when it is unset or
// "latest".
func parseClusterVersion(cluster *nanookv1.PolarsNanookCluster) (*utilversion.Version, error) {
	if cluster.Spec.Version == "" || cluster.Spec.Version == nanookv1.LatestVersion {
		return nil, nil
	}
	v, err := utilversion.ParseSemantic(cluster.Spec.Version)
	if err != nil {
		return nil, fmt.Errorf("spec.version %q is not a semantic version: %w", cluster.Spec.Version, err)
	}
	return v, nil
}

// versionAtLeast reports whether spec.version is at least minVersion. An
// unset or "latest" version counts as the newest release. An unparseable one
// also returns true; the reconciler rejects it before building pods.
func versionAtLeast(cluster *nanookv1.PolarsNanookCluster, minVersion *utilversion.Version) bool {
	v, err := parseClusterVersion(cluster)
	return err != nil || v == nil || v.AtLeast(minVersion)
}

// clusterVersion parses spec.version and enforces the supported minimum,
// returning nil when the version is unset. The schema validates the format
// at admission; this also covers objects admitted under an older schema.
func clusterVersion(cluster *nanookv1.PolarsNanookCluster) (*utilversion.Version, error) {
	v, err := parseClusterVersion(cluster)
	if v == nil || err != nil {
		return nil, err
	}
	if v.LessThan(minSupportedVersion) {
		return nil, fmt.Errorf("spec.version %q is not supported: this operator requires at least %s", cluster.Spec.Version, minSupportedVersion)
	}
	if cluster.Spec.License.Cloud != nil && v.LessThan(minCloudLicenseVersion) {
		return nil, fmt.Errorf("spec.version %q does not support the cloud license: it requires at least %s", cluster.Spec.Version, minCloudLicenseVersion)
	}
	if autoscalingEnabled(cluster) && v.LessThan(minAutoscalingVersion) {
		return nil, fmt.Errorf("spec.version %q does not support autoscaling: it requires at least %s", cluster.Spec.Version, minAutoscalingVersion)
	}
	if ooc := cluster.Spec.WorkerPool.OutOfCore; ooc != nil && ooc.OOMKillThresholdMB != nil && v.LessThan(minOOMKillThresholdVersion) {
		return nil, fmt.Errorf("spec.version %q does not support workerPool.outOfCore.oomKillThresholdMB: it requires at least %s", cluster.Spec.Version, minOOMKillThresholdVersion)
	}
	return v, nil
}

// standardLabels returns the app.kubernetes.io labels set on every managed object.
func standardLabels(cluster *nanookv1.PolarsNanookCluster, component string) map[string]string {
	labels := map[string]string{
		"app.kubernetes.io/name":       appName,
		"app.kubernetes.io/instance":   cluster.Name,
		"app.kubernetes.io/component":  component,
		"app.kubernetes.io/managed-by": "polars-operator",
	}
	if tag := distTag(cluster); tag != "" {
		labels["app.kubernetes.io/version"] = tag
	}
	return labels
}

// applyPodLabels adds the selector and app.kubernetes.io labels to pod.
func applyPodLabels(pod *corev1.Pod, cluster *nanookv1.PolarsNanookCluster, component string) {
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[clusterLabel] = cluster.Name
	pod.Labels[componentLabel] = component
	maps.Copy(pod.Labels, standardLabels(cluster, component))
}

// composedRuntimeConfig builds the init containers, main-container overrides,
// env, and volumes for the composed runtime; zero values when no runtime is
// configured.
func composedRuntimeConfig(cluster *nanookv1.PolarsNanookCluster) (initContainers []corev1.Container, container corev1.Container, env []corev1.EnvVar, volumes []corev1.Volume, mounts []corev1.VolumeMount) {
	if cluster.Spec.Runtime == nil {
		return nil, corev1.Container{}, nil, nil, nil
	}
	composed := cluster.Spec.Runtime.Composed

	distRepository := defaultDistRepository
	var distPullPolicy corev1.PullPolicy
	if dist := composed.Dist; dist != nil {
		if dist.Repository != "" {
			distRepository = dist.Repository
		}
		if dist.PullPolicy != "" {
			distPullPolicy = dist.PullPolicy
		}
	}

	runtimeRepository, runtimeTag := defaultRuntimeRepository, defaultRuntimeTag
	var runtimePullPolicy corev1.PullPolicy
	if composed.Runtime != nil {
		if composed.Runtime.Repository != "" {
			runtimeRepository = composed.Runtime.Repository
		}
		if composed.Runtime.Tag != "" {
			runtimeTag = composed.Runtime.Tag
		}
		runtimePullPolicy = composed.Runtime.PullPolicy
	}

	extras := composed.PolarsExtras
	if extras == "" {
		extras = defaultPolarsExtras
	}

	distImage := fmt.Sprintf("%s:%s", distRepository, distTag(cluster))

	container = corev1.Container{
		Image:           fmt.Sprintf("%s:%s", runtimeRepository, runtimeTag),
		ImagePullPolicy: runtimePullPolicy,
		Command:         []string{releaseDataMountPath + "/setup.sh"},
		Args:            []string{releaseDataMountPath + "/bin/pc-cublet", "service"},
		WorkingDir:      "/tmp",
	}

	env = []corev1.EnvVar{
		{Name: "POLARS_EXTRAS", Value: extras},
		{Name: "POLARS_WHL_DIR", Value: releaseDataMountPath + "/whl"},
		{Name: "UV_PATH", Value: releaseDataMountPath + "/bin/uv"},
	}

	release := corev1.Volume{Name: releaseDataVolumeName}
	releaseMount := corev1.VolumeMount{Name: releaseDataVolumeName, MountPath: releaseDataMountPath}

	if iv := composed.ImageVolume; iv != nil && iv.Enabled {
		release.Image = &corev1.ImageVolumeSource{Reference: distImage, PullPolicy: distPullPolicy}
		releaseMount.SubPath = releaseDataImageSubPath
		releaseMount.ReadOnly = true
	} else {
		release.EmptyDir = &corev1.EmptyDirVolumeSource{}
		initContainers = append(initContainers, corev1.Container{
			Name:            "release",
			Image:           distImage,
			ImagePullPolicy: distPullPolicy,
			Command:         []string{"/bin/cp"},
			Args:            []string{"-a", "/opt/.", releaseDataMountPath},
			VolumeMounts:    []corev1.VolumeMount{releaseMount},
		})
	}

	volumes = []corev1.Volume{
		{Name: tmpDataVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		release,
	}
	mounts = []corev1.VolumeMount{
		{Name: tmpDataVolumeName, MountPath: "/tmp"},
		releaseMount,
	}

	if composed.Requirements != "" {
		initContainers = append(initContainers, corev1.Container{
			Name:            "requirements",
			Image:           fmt.Sprintf("%s:%s", runtimeRepository, runtimeTag),
			ImagePullPolicy: runtimePullPolicy,
			Command:         []string{"/bin/sh", "-c", `printf '%s' "$PYTHON_REQUIREMENTS_CONTENT" > ` + requirementsPath},
			Env: []corev1.EnvVar{
				{Name: "PYTHON_REQUIREMENTS_CONTENT", Value: composed.Requirements},
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: requirementsVolumeName, MountPath: requirementsMountPath},
			},
		})
		volumes = append(volumes, corev1.Volume{
			Name:         requirementsVolumeName,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		})
		mounts = append(mounts, corev1.VolumeMount{Name: requirementsVolumeName, MountPath: requirementsMountPath})
		env = append(env, corev1.EnvVar{Name: "PYTHON_REQUIREMENTS", Value: requirementsPath})
	}

	return initContainers, container, env, volumes, mounts
}

// enterpriseLicenseConfig returns the Secret volume + mount for the enterprise license file.
func enterpriseLicenseConfig(cluster *nanookv1.PolarsNanookCluster) ([]corev1.Volume, []corev1.VolumeMount) {
	enterprise := cluster.Spec.License.OnPremEnterprise
	if enterprise == nil {
		return nil, nil
	}

	volumes := []corev1.Volume{{
		Name: enterpriseLicenseVolume,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: enterprise.SecretName,
				Items:      []corev1.KeyToPath{{Key: enterprise.SecretProperty, Path: "license.json"}},
			},
		},
	}}
	mounts := []corev1.VolumeMount{{Name: enterpriseLicenseVolume, MountPath: enterpriseLicenseMountDir}}
	return volumes, mounts
}

// defaultSchedulerReadinessProbe is injected on port when the scheduler's
// first container doesn't define its own. tcpSocket, not grpc: the
// scheduler doesn't serve a gRPC health check on its client-facing port.
func defaultSchedulerReadinessProbe(port int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(port)},
		},
		InitialDelaySeconds: 1,
		PeriodSeconds:       1,
		FailureThreshold:    250,
	}
}

// defaultWorkerReadinessProbe is the gRPC readiness probe injected on port
// when the worker's first container doesn't define its own.
func defaultWorkerReadinessProbe(port int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			GRPC: &corev1.GRPCAction{Port: port},
		},
		InitialDelaySeconds: 1,
		PeriodSeconds:       1,
		FailureThreshold:    250,
	}
}

// checkpointPeriod returns the checkpoint period, defaulting to 20m.
func checkpointPeriod(checkpointSpec nanookv1.CheckpointSpec) string {
	if checkpointSpec.Period != nil {
		return checkpointSpec.Period.Duration.String()
	}
	return defaultCheckpointPeriod
}

func schedulerServiceName(cluster *nanookv1.PolarsNanookCluster) string {
	return fmt.Sprintf("%s-scheduler", cluster.Name)
}

func schedulerInternalServiceName(cluster *nanookv1.PolarsNanookCluster) string {
	return fmt.Sprintf("%s-scheduler-internal", cluster.Name)
}

func observatoryServiceName(cluster *nanookv1.PolarsNanookCluster) string {
	return fmt.Sprintf("%s-observatory", cluster.Name)
}

// pvcRefVolume builds a volume backed by the referenced claim.
func pvcRefVolume(name string, ref *nanookv1.PersistentVolumeClaimRef) corev1.Volume {
	return corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: ref.ClaimName},
		},
	}
}
