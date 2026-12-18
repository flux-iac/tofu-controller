package controllers

import (
	"context"
	"testing"
	"time"

	infrav1 "github.com/flux-iac/tofu-controller/api/v1alpha2"
	"github.com/flux-iac/tofu-controller/runner"
	"github.com/fluxcd/pkg/runtime/conditions"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestParseTerraformLockCreated(t *testing.T) {
	want := time.Date(2026, 9, 1, 8, 58, 5, 393443698, time.UTC)
	tests := []struct {
		name   string
		raw    string
		want   time.Time
		wantOK bool
	}{
		{"fractional seconds and utc offset", "2026-09-01 08:58:05.393443698 +0000 UTC", want, true},
		{"non-utc offset", "2026-09-01 10:58:05.393443698 +0200 CEST", want, true},
		{"whole seconds with zone", "2026-09-01 08:58:05 +0000 UTC", want.Truncate(time.Second), true},
		{"empty", "", time.Time{}, false},
		{"zero time", "0001-01-01 00:00:00 +0000 UTC", time.Time{}, false},
		{"not a time", "unknown", time.Time{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseTerraformLockCreated(tt.raw)
			if ok != tt.wantOK {
				t.Fatalf("got ok %v want %v", ok, tt.wantOK)
			}
			if !got.Equal(tt.want) {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

func TestMarkPlanStateLocked(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := infrav1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	lockCreated := time.Date(2026, 9, 1, 8, 58, 5, 393443698, time.UTC)
	const longName = "a-terraform-object-with-a-name-that-makes-the-pod-name-too-long"
	tests := []struct {
		name        string
		object      string
		who         string
		created     string
		podHostname string
		podCreated  time.Time
		want        string
	}{
		{name: "previous runner", who: "runner@example-tf-runner", podCreated: lockCreated.Add(48 * time.Minute), want: infrav1.TFExecLockOrphanedReason},
		{name: "previous runner with its own hostname", who: "runner@example", podHostname: "example", podCreated: lockCreated.Add(48 * time.Minute), want: infrav1.TFExecLockOrphanedReason},
		{name: "previous runner with a shortened hostname", object: longName, who: "runner@" + longName, podCreated: lockCreated.Add(48 * time.Minute), want: infrav1.TFExecLockOrphanedReason},
		{name: "current runner", who: "runner@example-tf-runner", podCreated: lockCreated.Add(-time.Minute), want: infrav1.TFExecLockHeldReason},
		{name: "someone on a workstation", who: "alice@laptop", podCreated: lockCreated.Add(48 * time.Minute), want: infrav1.TFExecLockHeldReason},
		{name: "runner of another object", who: "runner@other-example-tf-runner", podCreated: lockCreated.Add(48 * time.Minute), want: infrav1.TFExecLockHeldReason},
		{name: "zero lock time", who: "runner@example-tf-runner", created: "0001-01-01 00:00:00 +0000 UTC", podCreated: lockCreated.Add(48 * time.Minute), want: infrav1.TFExecLockHeldReason},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.object == "" {
				tt.object = "example"
			}
			if tt.created == "" {
				tt.created = lockCreated.String()
			}
			tf := &infrav1.Terraform{ObjectMeta: metav1.ObjectMeta{Name: tt.object, Namespace: "flux-system"}}
			key := getRunnerPodObjectKey(tf)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, CreationTimestamp: metav1.NewTime(tt.podCreated)},
				Spec:       corev1.PodSpec{Hostname: tt.podHostname},
			}
			r := &TerraformReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()}

			r.markPlanStateLocked(context.Background(), tf, &runner.StateLock{Id: "lock-id", Who: tt.who, Created: tt.created})

			c := conditions.Get(tf, infrav1.ConditionTypeStateLocked)
			if c == nil {
				t.Fatal("expected StateLocked condition")
			}
			if c.Reason != tt.want {
				t.Fatalf("got reason %q want %q", c.Reason, tt.want)
			}
		})
	}
}
