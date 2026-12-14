package controllers

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	infrav1 "github.com/flux-iac/tofu-controller/api/v1alpha2"
	"github.com/fluxcd/pkg/apis/meta"
	"github.com/fluxcd/pkg/runtime/acl"
	"github.com/fluxcd/pkg/runtime/conditions"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// TestCrossNamespaceDependsOnIsTerminal checks a cross-namespace dependsOn
// denial is handled like a cross-namespace source denial: Stalled and
// Ready False AccessDenied, a Warning event, and a terminal error.
func TestCrossNamespaceDependsOnIsTerminal(t *testing.T) {
	g := NewWithT(t)
	src := helloWorldSource(newArtifactServer(t))
	obj := fakeTerraform("depends-on-denied")
	obj.Spec.DependsOn = []meta.NamespacedObjectReference{{Name: "dep", Namespace: "other"}}
	conditions.MarkReconciling(obj, meta.ProgressingReason, "Fulfilling prerequisites")

	c, patcher := newFakePatcher(t, obj, src)
	r := newFakeReconciler(c)
	r.NoCrossNamespaceRefs = true

	err := r.checkDependencies(context.Background(), obj, src)
	g.Expect(err).To(HaveOccurred())
	res, err := r.dependenciesNotReady(context.Background(), patcher, obj, src.GetArtifact().Revision, err)

	g.Expect(res).To(Equal(reconcile.Result{}))
	g.Expect(err).To(HaveOccurred())
	g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "error should be terminal")

	g.Expect(conditions.IsTrue(obj, meta.StalledCondition)).To(BeTrue())
	g.Expect(conditions.GetReason(obj, meta.StalledCondition)).To(Equal(infrav1.AccessDeniedReason))
	g.Expect(conditions.IsFalse(obj, meta.ReadyCondition)).To(BeTrue())
	g.Expect(conditions.GetReason(obj, meta.ReadyCondition)).To(Equal(infrav1.AccessDeniedReason))
	g.Expect(conditions.Has(obj, meta.ReconcilingCondition)).To(BeFalse())

	recorded := drainEvents(r.EventRecorder.(*events.FakeRecorder))
	g.Expect(recorded).To(HaveLen(1))
	g.Expect(recorded[0]).To(ContainSubstring(corev1.EventTypeWarning))
	g.Expect(recorded[0]).To(ContainSubstring(infrav1.AccessDeniedReason))
}

// TestDependsOnDifferentSourceWaitsForDependencyToCatchUp checks that a
// dependency reading a different source than its dependant only counts as
// ready once it has planned or applied the current artifact of its own
// source.
func TestDependsOnDifferentSourceWaitsForDependencyToCatchUp(t *testing.T) {
	const (
		oldRevision = "main@sha1:1111111111111111111111111111111111111111"
		newRevision = "main@sha1:2222222222222222222222222222222222222222"
	)

	tests := []struct {
		name        string
		approvePlan string
		depSource   func(srv *httptest.Server) client.Object
		lastApplied string
		lastPlanned string
		wantErr     string
	}{
		{
			name:        "drift-detection-only dependency is not compared with its source",
			approvePlan: infrav1.ApprovePlanDisableValue,
			depSource:   func(srv *httptest.Server) client.Object { return dependencySource(srv, newRevision) },
		},
		{
			name:        "dependency applied the current artifact of its source",
			depSource:   func(srv *httptest.Server) client.Object { return dependencySource(srv, newRevision) },
			lastApplied: newRevision,
		},
		{
			name:        "dependency planned the current artifact of its source with no changes",
			depSource:   func(srv *httptest.Server) client.Object { return dependencySource(srv, newRevision) },
			lastApplied: oldRevision,
			lastPlanned: newRevision,
		},
		{
			name:        "dependency has not reconciled the current artifact of its source",
			depSource:   func(srv *httptest.Server) client.Object { return dependencySource(srv, newRevision) },
			lastApplied: oldRevision,
			lastPlanned: oldRevision,
			wantErr:     "dependency 'flux-system/dep' is not updated yet",
		},
		{
			name: "dependency source has no artifact",
			depSource: func(srv *httptest.Server) client.Object {
				s := dependencySource(srv, newRevision)
				s.Status.Artifact = nil
				return s
			},
			lastApplied: oldRevision,
			wantErr:     "dependency 'flux-system/dep' source has no artifact yet",
		},
		{
			name:        "dependency source does not exist",
			depSource:   nil,
			lastApplied: oldRevision,
			wantErr:     "dependency 'flux-system/dep' source is not available",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			srv := newArtifactServer(t)
			src := helloWorldSource(srv)

			dep := fakeTerraform("dep")
			dep.Spec.SourceRef.Name = "dep-source"
			if tt.approvePlan != "" {
				dep.Spec.ApprovePlan = tt.approvePlan
			}
			dep.Status.ObservedGeneration = dep.Generation
			dep.Status.LastAppliedRevision = tt.lastApplied
			dep.Status.LastPlannedRevision = tt.lastPlanned
			conditions.MarkTrue(dep, meta.ReadyCondition, infrav1.TFExecApplySucceedReason, "Applied")

			obj := fakeTerraform("dependant")
			obj.Spec.DependsOn = []meta.NamespacedObjectReference{{Name: "dep"}}

			others := []client.Object{src, dep}
			if tt.depSource != nil {
				others = append(others, tt.depSource(srv))
			}
			c, _ := newFakePatcher(t, obj, others...)
			// The fake client drops status on create; write the dependency's
			// status the way the controller would.
			g.Expect(c.Status().Update(context.Background(), dep)).To(Succeed())
			r := newFakeReconciler(c)

			err := r.checkDependencies(context.Background(), obj, src)
			if tt.wantErr == "" {
				g.Expect(err).ToNot(HaveOccurred())
				return
			}
			g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
			g.Expect(acl.IsAccessDenied(err)).To(BeFalse(), "a dependency that is behind is not an access error of the dependant")
		})
	}
}

// TestDependsOnSameSourceComparesTheDependantRevision checks the existing
// behaviour for a dependency that reads the same source is unchanged.
func TestDependsOnSameSourceComparesTheDependantRevision(t *testing.T) {
	g := NewWithT(t)
	src := helloWorldSource(newArtifactServer(t))

	dep := fakeTerraform("dep")
	dep.Status.ObservedGeneration = dep.Generation
	dep.Status.LastAppliedRevision = "main@sha1:1111111111111111111111111111111111111111"
	conditions.MarkTrue(dep, meta.ReadyCondition, infrav1.TFExecApplySucceedReason, "Applied")

	obj := fakeTerraform("dependant")
	obj.Spec.DependsOn = []meta.NamespacedObjectReference{{Name: "dep"}}

	c, _ := newFakePatcher(t, obj, src, dep)
	g.Expect(c.Status().Update(context.Background(), dep)).To(Succeed())
	r := newFakeReconciler(c)

	err := r.checkDependencies(context.Background(), obj, src)
	g.Expect(err).To(MatchError(ContainSubstring("dependency 'flux-system/dep' is not updated yet")))

	// checkDependencies added its finalizer to dep: read it back first.
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(dep), dep)).To(Succeed())
	dep.Status.LastAppliedRevision = src.GetArtifact().Revision
	g.Expect(c.Status().Update(context.Background(), dep)).To(Succeed())
	g.Expect(r.checkDependencies(context.Background(), obj, src)).To(Succeed())
}

// dependencySource is a GitRepository, other than helloWorldSource, whose
// artifact is at revision.
func dependencySource(srv *httptest.Server, revision string) *sourcev1.GitRepository {
	s := helloWorldSource(srv)
	s.Name = "dep-source"
	s.Status.Artifact.Revision = revision
	return s
}
