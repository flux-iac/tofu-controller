package branchplanner

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"strconv"
	"sync"
	"text/template"

	"github.com/flux-iac/tofu-controller/api/plan"
	infrav1 "github.com/flux-iac/tofu-controller/api/v1alpha2"
	"github.com/flux-iac/tofu-controller/internal/config"
	"github.com/flux-iac/tofu-controller/internal/git/provider"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	//go:embed plan-comment.tpl
	planCommentTemplate string

	//go:embed error-comment.tpl
	errorCommentTemplate string

	parsedPlanTemplate  = template.Must(template.New("plan-comment").Parse(planCommentTemplate))
	parsedErrorTemplate = template.Must(template.New("error-comment").Parse(errorCommentTemplate))
)

type Informer struct {
	sharedInformer      cache.SharedIndexInformer
	handlers            cache.ResourceEventHandlerFuncs
	log                 logr.Logger
	client              client.Client
	gitProvider         provider.Provider
	providerOptsFn      func(ctx context.Context) ([]provider.ProviderOption, error)
	gitProviderParserFn provider.URLParserFn

	mux    *sync.RWMutex
	synced bool
}

type Option func(s *Informer) error

func NewInformer(options ...Option) (*Informer, error) {
	informer := &Informer{
		gitProviderParserFn: provider.FromURL,
	}

	for _, opt := range options {
		if err := opt(informer); err != nil {
			return nil, err
		}
	}

	informer.mux = &sync.RWMutex{}
	informer.synced = false

	return informer, nil
}

func (i *Informer) HasSynced() bool {
	i.mux.RLock()
	defer i.mux.RUnlock()

	return i.synced
}

func (i *Informer) Start(ctx context.Context) error {
	if i.handlers.AddFunc == nil {
		i.handlers.AddFunc = i.addHandler
	}

	if i.handlers.UpdateFunc == nil {
		i.handlers.UpdateFunc = i.updateHandler
	}

	if i.handlers.DeleteFunc == nil {
		i.handlers.DeleteFunc = i.deleteHandler
	}

	i.sharedInformer.AddEventHandler(i.handlers)
	go i.sharedInformer.Run(ctx.Done())

	isSynced := cache.WaitForCacheSync(ctx.Done(), i.sharedInformer.HasSynced)
	i.mux.Lock()
	i.synced = isSynced
	i.mux.Unlock()

	if !i.synced {
		return fmt.Errorf("coudn't sync shared informer")
	}

	<-ctx.Done()

	return nil
}

func (i *Informer) SetAddHandler(fn func(any)) {
	i.handlers.AddFunc = fn
}

func (i *Informer) SetUpdateHandler(fn func(any, any)) {
	i.handlers.UpdateFunc = fn
}

func (i *Informer) SetDeleteHandler(fn func(any)) {
	i.handlers.DeleteFunc = fn
}

func (i *Informer) addHandler(obj any) {}

// updateHandler is called when a Terraform object is updated.
// It checks if the plan has been updated and if so, it creates a new PR comment to show the plan diff.
func (i *Informer) updateHandler(oldObj, newObj any) {
	if !i.synced {
		return
	}
	i.mux.RLock()
	defer i.mux.RUnlock()

	old := &infrav1.Terraform{}
	oldU, ok := oldObj.(*unstructured.Unstructured)
	if !ok {
		i.log.Info("previous object is not a unstructured.Unstructured object", "object", oldObj)

		return
	}
	err := runtime.DefaultUnstructuredConverter.FromUnstructured(oldU.Object, old)
	if err != nil {
		i.log.Error(err, "failed to convert previous object to Terraform object", "object", oldObj)
		return
	}

	new := &infrav1.Terraform{}
	newU, ok := newObj.(*unstructured.Unstructured)
	if !ok {
		i.log.Info("new object is not a unstructured.Unstructured object", "object", newObj)

		return
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(newU.Object, new); err != nil {
		i.log.Error(err, "failed to convert current object to Terraform object", "object", newObj)
		return
	}

	// Compare the two objects of the event. The object from the API server may
	// already hold the plan of a later event, which would post that plan twice.
	newPlan := i.isNewPlan(old, new)

	ctx := context.Background()

	// The informer cache does not update when the status field is updated, so we need to get the object from api server.
	if err := i.client.Get(ctx, client.ObjectKeyFromObject(new), new); err != nil {
		i.log.Info("failed getting object", "namespace", new.Namespace, "name", new.Name, "error", err)
		return
	}

	for _, condition := range new.Status.Conditions {
		if condition.Reason == infrav1.TFExecInitFailedReason || condition.Reason == infrav1.PostPlanningWebhookFailedReason {
			if ann := new.GetAnnotations(); ann != nil && ann[config.AnnotationErrorRevision] == new.Status.LastAttemptedRevision {
				break
			}

			i.log.Info("new error detected", "condition", condition, "name", new.Name)

			if err := i.addErrorAnnotation(ctx, new); err != nil {
				i.log.Error(err, "unable to add error annotation", "name", new.Name)

				// Do not create a comment if we couldn't add annotation. It's better to
				// not send the error and let the user debug (and be a bit angry), than
				// sending out 20 comments under a pull request with the same error
				// message.
				return
			}

			content, err := formatErrorOutput(condition.Message)
			if err != nil {
				i.log.Error(err, "failed to format error output")
				return
			}

			i.addCommentToPullRequest(ctx, new, content)

			return
		}
	}

	if new.Labels[config.LabelKey] != config.LabelValue {
		i.log.Info("Terraform object is not managed by the branch-based planner")

		return
	}

	if !newPlan {
		i.log.Info("Plan not updated", "namespace", new.Namespace, "name", new.Name, "pr-id", new.Labels[config.LabelPRIDKey])

		return
	}

	plan, err := i.getPlan(ctx, new)
	if err != nil {
		i.log.Error(err, "get plan output")

		return
	}

	if len(plan) == 0 {
		i.log.Info("Empty plan output")

		return
	}

	i.log.Info("Updated plan", "pr-id", new.Labels[config.LabelPRIDKey])

	content, err := formatPlanOutput(plan)
	if err != nil {
		i.log.Error(err, "failed to format plan output")
		return
	}

	i.addCommentToPullRequest(ctx, new, content)
}

func (i *Informer) deleteHandler(obj any) {}

func (i *Informer) addCommentToPullRequest(ctx context.Context, tf *infrav1.Terraform, content []byte) {
	gitProvider, repo, err := i.getRepo(ctx, tf)
	if err != nil {
		i.log.Error(err, "failed getting repository")
		return
	}

	prId, err := strconv.Atoi(tf.Labels[config.LabelPRIDKey])
	if err != nil {
		i.log.Error(err, "failed converting PR id to integer", "pr-id", tf.Labels[config.LabelPRIDKey], "namespace", tf.Namespace, "name", tf.Name)
	}

	commentID, err := strconv.Atoi(tf.Annotations[config.AnnotationCommentIDKey])
	if err != nil {
		i.log.Error(err, "failed converting comment id to integer", "comment-id", tf.Annotations[config.AnnotationCommentIDKey], "namespace", tf.Namespace, "name", tf.Name)
		commentID = 0
	}

	pr := provider.PullRequest{
		Repository: repo,
		Number:     prId,
	}

	// If commentID is 0, it means that the comment has not been created yet.
	if commentID == 0 {
		if _, err := gitProvider.AddCommentToPullRequest(ctx, pr, content); err != nil {
			i.log.Error(err, "failed adding comment to pull request", "pr-id", tf.Labels[config.LabelPRIDKey], "namespace", tf.Namespace, "name", tf.Name)
		}
		return
	}

	if err := gitProvider.UpdateCommentOfPullRequest(ctx, pr, commentID, content); err != nil {
		i.log.Error(err, "failed updating comment in pull request", "pr-id", tf.Labels[config.LabelPRIDKey], "comment-id", commentID, "namespace", tf.Namespace, "name", tf.Name)

		return
	}

	if err := i.removeCommentIDAnnotation(ctx, tf, commentID); err != nil {
		i.log.Error(err, "failed removing comment id from object", "pr-id", tf.Labels[config.LabelPRIDKey], "comment-id", commentID, "namespace", tf.Namespace, "name", tf.Name)
	}
}

func (i *Informer) addErrorAnnotation(ctx context.Context, tf *infrav1.Terraform) error {
	patch := client.MergeFrom(tf.DeepCopy())

	if annotations := tf.GetAnnotations(); annotations == nil {
		tf.SetAnnotations(map[string]string{
			config.AnnotationErrorRevision: tf.Status.LastAttemptedRevision,
		})
	} else {
		annotations[config.AnnotationErrorRevision] = tf.Status.LastAttemptedRevision
		tf.SetAnnotations(annotations)
	}

	return i.client.Patch(ctx, tf, patch)
}

func (i *Informer) removeCommentIDAnnotation(ctx context.Context, tf *infrav1.Terraform, commentID int) error {
	patch := client.MergeFrom(tf.DeepCopy())

	annotations := tf.GetAnnotations()
	if annotations == nil {
		return nil
	}

	delete(annotations, config.AnnotationCommentIDKey)
	tf.SetAnnotations(annotations)

	return i.client.Patch(ctx, tf, patch)
}

func (i *Informer) getPlan(ctx context.Context, obj *infrav1.Terraform) (string, error) {
	configMaps := &v1.ConfigMapList{}

	if err := i.client.List(ctx, configMaps, client.InNamespace(obj.GetNamespace()), client.MatchingLabels{
		plan.TFPlanNameLabel:      plan.SafeLabelValue(obj.GetName()),
		plan.TFPlanWorkspaceLabel: plan.SafeLabelValue(obj.WorkspaceName()),
	}); err != nil {
		return "", fmt.Errorf("unable to list plan configmaps: %s", err)
	}

	if len(configMaps.Items) == 0 {
		return "Please set `spec.storeReadablePlan: human` to view the plan", nil
	}

	tfPlan, err := plan.NewFromConfigMaps(obj.GetName(), obj.GetNamespace(), string(obj.GetUID()), configMaps.Items)
	if err != nil {
		return "", fmt.Errorf("unable to reconstruct plan from configmaps: %s", err)
	}

	return tfPlan.ToString(), nil
}

func (i *Informer) isNewPlan(old, new *infrav1.Terraform) bool {
	if new.Status.LastPlanAt == nil {
		return false
	}

	if old.Status.LastPlanAt == nil && new.Status.LastPlanAt != nil {
		return true
	}

	if new.Status.LastPlanAt.After(old.Status.LastPlanAt.Time) {
		return true
	}

	return false
}

func (i *Informer) getRepo(ctx context.Context, tf *infrav1.Terraform) (provider.Provider, provider.Repository, error) {
	if tf.Spec.SourceRef.Kind != sourcev1.GitRepositoryKind {
		return nil, provider.Repository{}, fmt.Errorf("branch based planner does not support source kind: %s", tf.Spec.SourceRef.Kind)
	}

	ref := client.ObjectKey{
		Namespace: tf.Spec.SourceRef.Namespace,
		Name:      tf.Spec.SourceRef.Name,
	}
	obj := &sourcev1.GitRepository{}
	if err := i.client.Get(ctx, ref, obj); err != nil {
		return nil, provider.Repository{}, fmt.Errorf("unable to get Source: %w", err)
	}

	repo, err := provider.RepoFromURL(obj.Spec.URL)
	if err != nil {
		return nil, provider.Repository{}, err
	}

	// A statically injected provider (e.g. via WithGitProvider in tests)
	// takes precedence.
	if i.gitProvider != nil {
		return i.gitProvider, repo, nil
	}

	if i.providerOptsFn == nil {
		return nil, provider.Repository{}, fmt.Errorf("no provider options getter configured")
	}

	// Resolve the provider per interaction so that a rotated token secret
	// (e.g. short-lived GitHub App installation tokens) is picked up just
	// in time.
	opts, err := i.providerOptsFn(ctx)
	if err != nil {
		return nil, provider.Repository{}, fmt.Errorf("failed to get provider options: %w", err)
	}
	opts = append([]provider.ProviderOption{provider.WithLogger(i.log)}, opts...)

	gitProvider, _, err := i.gitProviderParserFn(obj.Spec.URL, opts...)
	if err != nil {
		return nil, provider.Repository{}, fmt.Errorf("failed resolving git provider from URL: %w", err)
	}

	return gitProvider, repo, nil
}

func formatPlanOutput(planOutput string) ([]byte, error) {
	data := struct{ PlanOutput string }{PlanOutput: planOutput}

	var buf bytes.Buffer
	if err := parsedPlanTemplate.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("failed to format plan output: %w", err)
	}

	return buf.Bytes(), nil
}

func formatErrorOutput(message string) ([]byte, error) {
	data := struct{ ErrorMessage string }{ErrorMessage: message}

	var buf bytes.Buffer
	if err := parsedErrorTemplate.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("failed to format error output: %w", err)
	}

	return buf.Bytes(), nil
}
