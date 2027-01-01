package controllers

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	infrav1 "github.com/flux-iac/tofu-controller/api/v1alpha2"
	"github.com/flux-iac/tofu-controller/runner"
)

// terraformLockCreatedLayouts match tofu/terraform lock output. The first
// layout is time.Time.String(), which is what LockInfo typically prints.
var terraformLockCreatedLayouts = []string{
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04:05.999999999 -0700",
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
}

// parseTerraformLockCreated parses the Created value of a state lock, including
// sub-second precision and zone/offset when present. It reports false for a
// missing, unknown or zero time.
func parseTerraformLockCreated(value string) (time.Time, bool) {
	for _, layout := range terraformLockCreatedLayouts {
		if t, err := time.Parse(layout, strings.TrimSpace(value)); err == nil {
			return t, !t.IsZero()
		}
	}
	return time.Time{}, false
}

// lockedByRunner reports whether a runner Pod of the same name took the lock.
// Who is user@hostname.
func lockedByRunner(lock *runner.StateLock, pod *corev1.Pod) bool {
	hostname := pod.Name
	if pod.Spec.Hostname != "" {
		hostname = pod.Spec.Hostname
	}
	// Kubernetes cuts longer hostnames in the same way.
	if len(hostname) > 63 {
		hostname = strings.TrimRight(hostname[:63], "-.")
	}
	return strings.HasSuffix(lock.Who, "@"+hostname)
}

// markPlanStateLocked marks the state as locked. The reason is LockOrphaned when
// a runner Pod took the lock before the current runner Pod was created.
func (r *TerraformReconciler) markPlanStateLocked(ctx context.Context, terraform *infrav1.Terraform, lock *runner.StateLock) {
	infrav1.TerraformStateLocked(terraform, lock.Id, fmt.Sprintf("Terraform Locked with Lock Identifier: %s", lock.Id))

	created, ok := parseTerraformLockCreated(lock.Created)
	if !ok {
		return
	}
	var pod corev1.Pod
	if err := r.Get(ctx, getRunnerPodObjectKey(terraform), &pod); err != nil {
		return
	}
	if !lockedByRunner(lock, &pod) || !pod.CreationTimestamp.Time.After(created) {
		return
	}
	msg := fmt.Sprintf(
		"State lock %s looks orphaned: lock Created %s is before runner pod creationTimestamp %s",
		lock.Id,
		created.UTC().Format(time.RFC3339Nano),
		pod.CreationTimestamp.UTC().Format(time.RFC3339Nano),
	)
	ctrl.LoggerFrom(ctx).Info(msg)
	infrav1.TerraformLockOrphaned(terraform, lock.Id, msg)
}
