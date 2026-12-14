/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"bytes"
	"context"
	goerrors "errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"
	"github.com/tidwall/sjson"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	autoscalingv2beta2 "k8s.io/api/autoscaling/v2beta2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	v1 "github.com/quay/quay-operator/apis/quay/v1"
	quaycontext "github.com/quay/quay-operator/pkg/context"
	"github.com/quay/quay-operator/pkg/credentialsrequest"
	"github.com/quay/quay-operator/pkg/kustomize"
	"github.com/quay/quay-operator/pkg/middleware"
)

const (
	grafanaDashboardConfigMapNameSuffix   = "grafana-dashboard-quay"
	grafanaTitleJSONPath                  = "title"
	grafanaNamespaceFilterJSONPath        = "templating.list.1.options.0.value"
	grafanaNamespaceCurrentFilterJSONPath = "templating.list.1.current.value"
	grafanaNamespaceQueryJSONPath         = "templating.list.1.query"
	grafanaServiceFilterJSONPath          = "templating.list.2.options.0.value"
	grafanaServiceCurrentFilterJSONPath   = "templating.list.2.current.value"
	grafanaServiceQueryJSONPath           = "templating.list.2.query"
	clusterMonitoringLabelKey             = "openshift.io/cluster-monitoring"
	quayDashboardJSONKey                  = "quay.json"
	quayOperatorManagedLabelKey           = "quay-operator/managed-label"
	quayOperatorFinalizer                 = "quay-operator/finalizer"
	grafanaDashboardConfigNamespace       = "openshift-config-managed"
)

// QuayRegistryReconciler reconciles a QuayRegistry object
type QuayRegistryReconciler struct {
	client.Client
	Log                  logr.Logger
	Scheme               *runtime.Scheme
	EventRecorder        record.EventRecorder
	WatchNamespace       string
	Requeue              ctrl.Result
	SkipResourceRequests bool
	// APIReader reads straight from the API server, bypassing the cache.
	// Used where a stale read could be exploited. Falls back to Client if nil.
	APIReader client.Reader

	// Cached API discovery results (write-once, read-many)
	supportsRoutes             bool
	supportsCredentialsRequest bool
	clusterHostname            atomic.Pointer[string]
	clusterWildcardCert        atomic.Pointer[[]byte]
}

// manageQuayDeletion makes sure that we process a QuayRegistry once it is flagged for
// deletion. Removes the finalizer once it is done, requeues an event for the registry
// in case of failure.
func (r *QuayRegistryReconciler) manageQuayDeletion(
	ctx context.Context, quay *v1.QuayRegistry, log logr.Logger,
) (ctrl.Result, error) {
	log.Info("`QuayRegistry` to be deleted")
	if !controllerutil.ContainsFinalizer(quay, quayOperatorFinalizer) {
		return ctrl.Result{}, nil
	}

	if err := r.finalizeQuay(ctx, quay); err != nil {
		return r.Requeue, err
	}

	controllerutil.RemoveFinalizer(quay, quayOperatorFinalizer)
	if err := r.Update(ctx, quay); err != nil {
		return r.Requeue, err
	}

	return ctrl.Result{}, nil
}

// checkMigrationStatus checks the migration job status for a given QuayRegistry instance.
// This function verifies if the job ran successfully and sets its condition properly. The
// result of this function is always a ctrl.Result with a proper reschedule value. Once
// migration job has been finished this function sets quay.Status.CurrentVersion to the
// value of v1.QuayVersionCurrent, indicating that we have migrated to the current version.
func (r *QuayRegistryReconciler) checkMigrationStatus(
	ctx context.Context, quay *v1.QuayRegistry, log logr.Logger,
) (ctrl.Result, error) {
	log.Info("checking Quay upgrade `Job` completion")

	nsn := types.NamespacedName{
		Name:      fmt.Sprintf("%s-%s", quay.GetName(), v1.QuayUpgradeJobName),
		Namespace: quay.GetNamespace(),
	}

	var job batchv1.Job
	if err := r.Get(ctx, nsn, &job); err != nil {
		// similarly to when a v1.ConditionReasonMigrationsFailed occurs,
		// when the upgrade job is expected to exist but doesn't
		// (i.e. someone manually removed it) we want the reconcile loop
		// to run in its entirety, so we change the condition reason to
		// something other than migrations in progress.
		if errors.IsNotFound(err) {
			if err = r.updateWithCondition(
				ctx,
				quay,
				v1.ConditionComponentsCreated,
				metav1.ConditionFalse,
				v1.ConditionReasonMigrationsJobMissing,
				"upgrade job not found",
			); err != nil {
				log.Error(err, "failed to update `conditions` of `QuayRegistry`")
			}
			return r.Requeue, nil
		}

		log.Error(err, "could not retrieve Quay upgrade `Job`")
		return r.Requeue, nil
	}

	if job.Status.Active == 1 {
		log.Info("Upgrade job running, requeueing reconcile...")
		return r.Requeue, nil
	}

	if job.Status.Succeeded == 1 {
		log.Info("Quay upgrade complete, updating `status.currentVersion`")

		condition := v1.Condition{
			Type:               v1.ConditionComponentsCreated,
			Status:             metav1.ConditionTrue,
			Reason:             v1.ConditionReasonComponentsCreationSuccess,
			Message:            "All registry components created",
			LastUpdateTime:     metav1.Now(),
			LastTransitionTime: metav1.Now(),
		}
		quay.Status.CurrentVersion = v1.QuayVersionCurrent
		quay.Status.Conditions = v1.SetCondition(quay.Status.Conditions, condition)

		if err := r.Status().Update(ctx, quay); err != nil {
			log.Error(err, "could not update status with current version")
			return r.Requeue, nil
		}

		log.Info("successfully updated `status` after Quay upgrade")
		return r.Requeue, nil
	}

	log.Info("upgrade job failed or crashed.", "upgrade-job-status", job.Status)

	// a kube job can be Active, Succeeded or Failed.
	// we explicitly check for Active and Succeeded above. if no pods
	// are in either state it means the job either failed or crashed.
	// crashed pods are not marked as Failed, so we don't check.
	//
	// when the job crashes or fails, the next reconciliation to run
	// will think that migrations are currently not running, since
	// we change the condition reason to v1.ConditionReasonMigrationsFailed.
	// this doesn't necessarily describe reality, because kube will
	// retry failed jobs for us, but it's desired behaviour because
	// when the migration job fails due to misconfiguration, then the
	// reconcile function should be allowed to proceed.
	msg := "failed to run migrations"
	for _, cond := range job.Status.Conditions {
		if cond.Type == batchv1.JobFailed && cond.Status == corev1.ConditionTrue {
			msg = cond.Message
			break
		}
	}

	if err := r.updateWithCondition(
		ctx,
		quay,
		v1.ConditionComponentsCreated,
		metav1.ConditionFalse,
		v1.ConditionReasonMigrationsFailed,
		msg,
	); err != nil {
		log.Error(err, "failed to update `conditions` of `QuayRegistry`")
	}

	return r.Requeue, nil
}

// checkPostgresUpgradeStatus checks the postgres upgrade job status for a given QuayRegistry instance.
// This function verifies if the job ran successfully and sets its condition properly. The
// result of this function is always a ctrl.Result with a proper reschedule value. Once
// postgres upgrade job has been finished this function sets quay.Status.CurrentVersion to the
// value of v1.QuayVersionCurrent, indicating that we have migrated to the current version.
func (r *QuayRegistryReconciler) checkPostgresUpgradeStatus(
	ctx context.Context, quay *v1.QuayRegistry, log logr.Logger,
) (ctrl.Result, error) {
	log.Info("checking postgres upgrade `Job` completion")

	postgresUpgradeJobName := fmt.Sprintf("%s-%s", quay.GetName(), v1.PostgresUpgradeJobName)
	clairPostgresUpgradeJobName := fmt.Sprintf("%s-%s", quay.GetName(), v1.ClairPostgresUpgradeJobName)

	jobs := []string{postgresUpgradeJobName, clairPostgresUpgradeJobName}

	for _, jobName := range jobs {
		nsn := types.NamespacedName{
			Name:      jobName,
			Namespace: quay.GetNamespace(),
		}

		var job batchv1.Job
		if err := r.Get(ctx, nsn, &job); err != nil {
			if errors.IsNotFound(err) {
				continue
			}

			log.Error(err, "could not retrieve postgres upgrade `Job`")
			return r.Requeue, nil
		}

		if job.Status.Active == 1 {
			log.Info(fmt.Sprintf("%s running, requeueing reconcile...", jobName))
			return r.Requeue, nil
		}

		if job.Status.Succeeded == 1 {
			log.Info(fmt.Sprintf("%s upgrade complete", jobName))
			var oldPostgresDeploymentName string
			if jobName == clairPostgresUpgradeJobName {
				oldPostgresDeploymentName = fmt.Sprintf("%s-%s", quay.GetName(), "clair-postgres-old")
			} else {
				oldPostgresDeploymentName = fmt.Sprintf("%s-%s", quay.GetName(), "quay-database-old")
			}
			oldPostgresDeployment := &appsv1.Deployment{}
			if err := r.Get(
				ctx,
				types.NamespacedName{
					Name:      oldPostgresDeploymentName,
					Namespace: quay.GetNamespace(),
				},
				oldPostgresDeployment,
			); err != nil {
				r.Log.Info(fmt.Sprintf("%s deployment not found, skipping", oldPostgresDeploymentName))
				continue
			}

			// Remove owner reference
			obj, err := v1.RemoveOwnerReference(quay, oldPostgresDeployment)
			if err != nil {
				log.Error(err, "could not remove owner reference from old postgres deployment")
			}

			// Delete old postgres deployment
			if err := r.Delete(
				ctx,
				obj,
			); err != nil {
				r.Log.Error(err, fmt.Sprintf("%s deployment could not be deleted", oldPostgresDeploymentName))
			}

			oldPostgresServiceName := fmt.Sprintf("%s-%s", quay.GetName(), "clair-postgres-old")
			oldPostgresService := &corev1.Service{}
			if err := r.Get(
				ctx,
				types.NamespacedName{
					Name:      oldPostgresServiceName,
					Namespace: quay.GetNamespace(),
				},
				oldPostgresService,
			); err != nil {
				r.Log.Info(fmt.Sprintf("%s service not found, skipping", oldPostgresServiceName))
				continue
			}

			// Remove owner reference from old service
			obj, err = v1.RemoveOwnerReference(quay, oldPostgresService)
			if err != nil {
				log.Error(err, "could not remove owner reference from old postgres service")
			}

			// Delete old postgres deployment
			if err := r.Delete(
				ctx,
				obj,
			); err != nil {
				r.Log.Error(err, fmt.Sprintf("%s service could not be deleted", oldPostgresServiceName))
			}

			// Remove owner reference from old pvc so user can delete when ready
			var oldPostgresPVCName string
			if jobName == clairPostgresUpgradeJobName {
				oldPostgresPVCName = fmt.Sprintf("%s-%s", quay.GetName(), "clair-postgres")
			} else {
				oldPostgresPVCName = fmt.Sprintf("%s-%s", quay.GetName(), "quay-database")
			}
			oldPostgresPVC := &corev1.PersistentVolumeClaim{}
			if err := r.Get(
				ctx,
				types.NamespacedName{
					Name:      oldPostgresPVCName,
					Namespace: quay.GetNamespace(),
				},
				oldPostgresPVC,
			); err != nil {
				r.Log.Info(fmt.Sprintf("%s pvc not found, skipping", oldPostgresDeploymentName))
				continue
			}
			if _, err := v1.RemoveOwnerReference(quay, oldPostgresPVC); err != nil {
				log.Error(err, "could not remove owner reference from old postgres pvc")
			}

			// If user did not set POSTGRES_UPGRADE_DELETE_BACKUP or POSTGRES_UPGRADE_DELETE_BACKUP=false, then we should not delete the old PVC
			delBackup, exists := os.LookupEnv("POSTGRES_UPGRADE_DELETE_BACKUP")
			if !exists || (exists && delBackup == "false") {
				continue
			}

			// Delete old PVC
			if err := r.Delete(ctx, oldPostgresPVC); err != nil {
				r.Log.Error(err, fmt.Sprintf("Failed to delete PVC %s", oldPostgresPVC.Name))
			} else {
				r.Log.Info(fmt.Sprintf("Successfully deleted PVC %s", oldPostgresPVC.Name))
			}

			continue
		}

		log.Info("upgrade job failed or crashed.", "upgrade-job-status", job.Status)
		msg := "failed to run postgres upgrade"
		for _, cond := range job.Status.Conditions {
			if cond.Type == batchv1.JobFailed && cond.Status == corev1.ConditionTrue {
				msg = cond.Message
				break
			}
		}

		if err := r.updateWithCondition(
			ctx,
			quay,
			v1.ConditionComponentsCreated,
			metav1.ConditionFalse,
			v1.ConditionReasonPostgresUpgradeFailed,
			msg,
		); err != nil {
			log.Error(err, "failed to update `conditions` of `QuayRegistry`")
		}

		return r.Requeue, nil
	}

	condition := v1.Condition{
		Type:               v1.ConditionComponentsCreated,
		Status:             metav1.ConditionTrue,
		Reason:             v1.ConditionReasonComponentsCreationSuccess,
		Message:            "All registry components created",
		LastUpdateTime:     metav1.Now(),
		LastTransitionTime: metav1.Now(),
	}
	quay.Status.Conditions = v1.SetCondition(quay.Status.Conditions, condition)

	if err := r.Status().Update(ctx, quay); err != nil {
		log.Error(err, "could not update status with current version")
		return r.Requeue, nil
	}

	log.Info("successfully updated `status` after Quay upgrade")
	return r.Requeue, nil
}

// createInitialBundleSecret creates a new config bundle secret for provided QuayRegistry
// object, the created bundle contains a default quay config and is then populated as
// ConfigBundleSecret. QuayRegistry is updated and a reschedule Result is returned.
func (r *QuayRegistryReconciler) createInitialBundleSecret(
	ctx context.Context, quay *v1.QuayRegistry, log logr.Logger,
) (ctrl.Result, error) {
	log.Info("`spec.configBundleSecret` is unset. Creating base `Secret`")

	baseConfigBundle := v1.EnsureOwnerReference(
		quay,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: fmt.Sprintf("%s-config-bundle-", quay.GetName()),
				Namespace:    quay.GetNamespace(),
			},
			Data: map[string][]byte{
				"config.yaml": encode(kustomize.BaseQuayConfig()),
			},
		},
	)

	if err := r.Create(ctx, baseConfigBundle); err != nil {
		return r.reconcileWithCondition(
			ctx,
			quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			fmt.Sprintf("unable to create base config bundle `Secret`: %s", err),
		)
	}

	quay.Spec.ConfigBundleSecret = baseConfigBundle.GetName()
	if err := r.Update(ctx, quay); err != nil {
		log.Error(err, "unable to update `spec.configBundleSecret`")
		return r.Requeue, err
	}

	log.Info("successfully updated `spec.configBundleSecret`")
	return r.Requeue, nil
}

// GetConfigBundleSecret returns the secret used to configure provided QuayRegistry
// instance.
func (r *QuayRegistryReconciler) GetConfigBundleSecret(
	ctx context.Context, quay *v1.QuayRegistry,
) (*corev1.Secret, error) {
	secnsn := types.NamespacedName{
		Namespace: quay.GetNamespace(),
		Name:      quay.Spec.ConfigBundleSecret,
	}

	bundle := &corev1.Secret{}
	if err := r.Get(ctx, secnsn, bundle); err != nil {
		return nil, err
	}

	return bundle, nil
}

// GetOldConfigBundleSecrets returns all of the secrets with the prefix `<quayregistry-name>-config-bundle-`
// in the same namespace as the QuayRegistry. This is used to clean up old config bundle secrets
// when a new config bundle secret is created.
func (r *QuayRegistryReconciler) GetOldConfigBundleSecrets(
	ctx context.Context, quay *v1.QuayRegistry,
) ([]corev1.Secret, error) {
	secretList := &corev1.SecretList{}
	if err := r.List(
		ctx,
		secretList,
		client.InNamespace(quay.GetNamespace()),
	); err != nil {
		return nil, err
	}
	if len(secretList.Items) == 0 {
		return nil, goerrors.New("no unused secrets found")
	}
	var oldConfigBundleSecrets []corev1.Secret
	for _, secret := range secretList.Items {
		if strings.HasPrefix(secret.Name, quay.GetName()+"-quay-config-secret") && secret.Name != quay.Spec.ConfigBundleSecret {
			oldConfigBundleSecrets = append(oldConfigBundleSecrets, secret)
		}
	}
	return oldConfigBundleSecrets, nil
}

func (r *QuayRegistryReconciler) cleanupProgrammaticBootstrapTokenResources(
	ctx context.Context, quay *v1.QuayRegistry, log logr.Logger,
) error {
	name := kustomize.BootstrapTokenSecretName(quay)
	objects := []struct {
		kind string
		obj  client.Object
	}{
		{kind: "Secret", obj: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: quay.GetNamespace()}}},
		{kind: "Role", obj: &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: quay.GetNamespace()}}},
		{kind: "RoleBinding", obj: &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: quay.GetNamespace()}}},
	}

	for _, object := range objects {
		if err := r.Delete(ctx, object.obj); err != nil && !errors.IsNotFound(err) {
			log.Error(err, "could not delete stale programmatic bootstrap token resource", "kind", object.kind, "name", object.obj.GetName())
			return err
		}
	}

	return nil
}

const (
	stsCredentialRequestSuffix    = "aws-credentials"
	stsCredentialSecretSuffix     = "aws-sts-credentials"
	stsCloudTokenPath             = "/var/run/secrets/openshift/serviceaccount/token"
	stsProvisionTimeout           = 5 * time.Minute
	stsRequestTimestampAnnotation = "quay.redhat.com/sts-requested-at"
)

// ensureCredentialsRequest creates or updates the CredentialsRequest for STS
// authentication and checks whether CCO has provisioned the resulting Secret.
func (r *QuayRegistryReconciler) ensureCredentialsRequest(
	ctx context.Context,
	qctx *quaycontext.QuayRegistryContext,
	quay *v1.QuayRegistry,
) (ctrl.Result, error) {
	if !qctx.StorageSTSEnabled {
		return ctrl.Result{}, nil
	}

	crName := fmt.Sprintf("%s-%s", quay.GetName(), stsCredentialRequestSuffix)
	secretName := fmt.Sprintf("%s-%s", quay.GetName(), stsCredentialSecretSuffix)
	saName := fmt.Sprintf("%s-quay-app", quay.GetName())

	desired, err := credentialsrequest.NewCredentialsRequest(
		crName, quay.GetNamespace(),
		secretName, quay.GetNamespace(),
		qctx.STSRoleARN, stsCloudTokenPath,
		[]string{saName}, qctx.STSStorageBuckets,
	)
	if err != nil {
		return r.Requeue, fmt.Errorf("unable to build CredentialsRequest: %w", err)
	}

	desired.SetOwnerReferences([]metav1.OwnerReference{credentialsRequestOwnerReference(quay)})
	desired.SetAnnotations(map[string]string{
		stsRequestTimestampAnnotation: time.Now().UTC().Format(time.RFC3339Nano),
	})

	var existing unstructured.Unstructured
	existing.SetGroupVersionKind(credentialsrequest.CredentialsRequestGVK)
	err = r.Get(ctx, types.NamespacedName{Name: crName, Namespace: quay.GetNamespace()}, &existing)
	if err != nil {
		if !errors.IsNotFound(err) {
			return r.Requeue, fmt.Errorf("unable to get CredentialsRequest: %w", err)
		}

		r.Log.Info("creating CredentialsRequest for STS", "name", crName)
		if err := r.Create(ctx, desired); err != nil {
			return r.Requeue, fmt.Errorf("unable to create CredentialsRequest: %w", err)
		}

		qctx.STSCredentialProvisioned = false
		return r.Requeue, nil
	}

	if !credentialsRequestOwnedBy(&existing, quay) {
		return r.Requeue, fmt.Errorf("CredentialsRequest %s/%s already exists and is not owned by this QuayRegistry", quay.GetNamespace(), crName)
	}

	// Update the CredentialsRequest if its spec has changed.
	existingSpec, _, _ := unstructured.NestedMap(existing.Object, "spec")
	desiredSpec, _, _ := unstructured.NestedMap(desired.Object, "spec")
	if !reflect.DeepEqual(existingSpec, desiredSpec) {
		r.Log.Info("updating CredentialsRequest spec", "name", crName)
		existing.Object["spec"] = desired.Object["spec"]
		annotations := existing.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[stsRequestTimestampAnnotation] = time.Now().UTC().Format(time.RFC3339Nano)
		existing.SetAnnotations(annotations)
		if err := r.Update(ctx, &existing); err != nil {
			return r.Requeue, fmt.Errorf("unable to update CredentialsRequest: %w", err)
		}
		return r.Requeue, nil
	}

	provisioned, _, err := unstructured.NestedBool(existing.Object, "status", "provisioned")
	if err != nil {
		return r.Requeue, fmt.Errorf("unable to read CredentialsRequest provisioned status: %w", err)
	}
	lastSyncGeneration, _, err := unstructured.NestedInt64(existing.Object, "status", "lastSyncGeneration")
	if err != nil {
		return r.Requeue, fmt.Errorf("unable to read CredentialsRequest sync generation: %w", err)
	}
	if !provisioned || lastSyncGeneration != existing.GetGeneration() {
		return r.waitForSTSCredentials(ctx, quay, &existing,
			"Cloud Credential Operator has not provisioned the current CredentialsRequest generation")
	}

	var ccoSecret corev1.Secret
	err = r.Get(ctx, types.NamespacedName{Name: secretName, Namespace: quay.GetNamespace()}, &ccoSecret)
	if err != nil {
		if !errors.IsNotFound(err) {
			return r.Requeue, fmt.Errorf("unable to check CCO Secret: %w", err)
		}
		return r.waitForSTSCredentials(ctx, quay, &existing,
			"Cloud Credential Operator has not created the requested Secret")
	}

	credentialsData, ok := ccoSecret.Data["credentials"]
	if !ok {
		return r.reconcileWithCondition(
			ctx, quay,
			v1.ConditionTypeRolloutBlocked, metav1.ConditionTrue,
			v1.ConditionReasonCredentialRequestNotProvisioned,
			"CCO Secret exists but does not contain a 'credentials' key",
		)
	}
	if err := validateSTSSharedCredentials(credentialsData, qctx.STSRoleARN, stsCloudTokenPath); err != nil {
		return r.reconcileWithCondition(
			ctx, quay,
			v1.ConditionTypeRolloutBlocked, metav1.ConditionTrue,
			v1.ConditionReasonCredentialRequestNotProvisioned,
			fmt.Sprintf("CCO Secret does not contain valid STS web identity credentials: %s", err),
		)
	}

	qctx.STSCredentialSecretName = secretName
	qctx.STSCredentialProvisioned = true
	r.Log.Info("STS credentials provisioned by CCO", "secret", secretName)
	return ctrl.Result{}, nil
}

func credentialsRequestOwnerReference(quay *v1.QuayRegistry) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: v1.GroupVersion.String(),
		Kind:       "QuayRegistry",
		Name:       quay.GetName(),
		UID:        quay.GetUID(),
	}
}

func credentialsRequestOwnedBy(request metav1.Object, quay *v1.QuayRegistry) bool {
	desired := credentialsRequestOwnerReference(quay)
	for _, owner := range request.GetOwnerReferences() {
		if owner.APIVersion == desired.APIVersion && owner.Kind == desired.Kind &&
			owner.Name == desired.Name && owner.UID == desired.UID {
			return true
		}
	}
	return false
}

func (r *QuayRegistryReconciler) waitForSTSCredentials(
	ctx context.Context,
	quay *v1.QuayRegistry,
	request metav1.Object,
	detail string,
) (ctrl.Result, error) {
	requestedAt := request.GetCreationTimestamp().Time
	if value := request.GetAnnotations()[stsRequestTimestampAnnotation]; value != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			requestedAt = parsed
		}
	}
	elapsed := time.Since(requestedAt)
	if elapsed > stsProvisionTimeout {
		return r.reconcileWithCondition(
			ctx, quay,
			v1.ConditionTypeRolloutBlocked, metav1.ConditionTrue,
			v1.ConditionReasonCredentialRequestNotProvisioned,
			detail+". Verify CCO is running in Manual mode on an AWS STS cluster. See operator logs for details.",
		)
	}

	r.Log.Info("waiting for CCO to provision STS credentials", "elapsed", elapsed.Round(time.Second), "detail", detail)
	if err := r.updateWithCondition(
		ctx, quay,
		v1.ConditionTypeRolloutBlocked, metav1.ConditionTrue,
		v1.ConditionReasonCredentialRequestPending,
		"Waiting for Cloud Credential Operator to provision AWS credentials for STS authentication",
	); err != nil {
		return r.Requeue, fmt.Errorf("unable to update pending STS condition: %w", err)
	}
	return r.Requeue, nil
}

func validateSTSSharedCredentials(data []byte, roleARN, tokenPath string) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return fmt.Errorf("credentials file is empty")
	}

	values := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if found {
			values[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	if values["aws_access_key_id"] != "" || values["aws_secret_access_key"] != "" {
		return fmt.Errorf("credentials file contains static AWS access keys")
	}
	if values["role_arn"] != roleARN {
		return fmt.Errorf("role_arn does not match the configured ROLEARN")
	}
	if values["web_identity_token_file"] != tokenPath {
		return fmt.Errorf("web_identity_token_file does not match the projected service account token path")
	}
	return nil
}

func (r *QuayRegistryReconciler) cleanupCredentialsRequest(
	ctx context.Context,
	quay *v1.QuayRegistry,
) error {
	if !r.supportsCredentialsRequest {
		return nil
	}
	request := &unstructured.Unstructured{}
	request.SetGroupVersionKind(credentialsrequest.CredentialsRequestGVK)
	requestName := fmt.Sprintf("%s-%s", quay.GetName(), stsCredentialRequestSuffix)
	if err := r.Get(ctx, types.NamespacedName{Name: requestName, Namespace: quay.GetNamespace()}, request); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("unable to check for stale CredentialsRequest: %w", err)
	}
	if !credentialsRequestOwnedBy(request, quay) {
		r.Log.Info("leaving same-name CredentialsRequest that is not owned by this QuayRegistry", "name", requestName)
		return nil
	}
	r.Log.Info("deleting CredentialsRequest because STS no longer applies", "name", requestName)
	if err := r.Delete(ctx, request); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("unable to delete stale CredentialsRequest: %w", err)
	}
	return nil
}

// quayAppDeploymentRolledOut returns true when the quay-app Deployment has fully
// rolled out — that is, every desired replica is both updated and available. It is
// used to gate the deletion of old rendered config secrets so that no running pod
// is ever left unable to mount its config volume (PROJQUAY-9157).
//
// If the Deployment does not yet exist (first reconcile pass) the function returns
// true so that any pre-existing orphaned secrets are still cleaned up promptly.
func (r *QuayRegistryReconciler) quayAppDeploymentRolledOut(
	ctx context.Context, quay *v1.QuayRegistry,
) (bool, error) {
	name := fmt.Sprintf("%s-quay-app", quay.GetName())
	var deployment appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{
		Name:      name,
		Namespace: quay.GetNamespace(),
	}, &deployment); err != nil {
		if errors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}

	// The Deployment controller must have observed the latest spec before
	// its status counters are meaningful for the new revision. Without this
	// guard we can read stale counters from the previous (completed) rollout
	// and prematurely delete the old config secret (PROJQUAY-9157).
	if deployment.Status.ObservedGeneration < deployment.Generation {
		return false, nil
	}

	desired := int32(1)
	if deployment.Spec.Replicas != nil {
		desired = *deployment.Spec.Replicas
	}

	return deployment.Status.UpdatedReplicas == desired &&
		deployment.Status.AvailableReplicas == desired, nil
}

// +kubebuilder:rbac:groups=quay.redhat.com,resources=quayregistries,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=quay.redhat.com,resources=quayregistries/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=quay.redhat.com,resources=quayregistries/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods;services;secrets;configmaps;serviceaccounts;persistentvolumeclaims;events,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=endpoints,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;patch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=route.openshift.io,resources=routes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=route.openshift.io,resources=routes/custom-host,verbs=create
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=objectbucket.io,resources=objectbucketclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=prometheusrules;servicemonitors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=config.openshift.io,resources=apiservers;authentications;infrastructures,verbs=get;list;watch
// +kubebuilder:rbac:groups=operator.openshift.io,resources=cloudcredentials,verbs=get;list;watch
// +kubebuilder:rbac:groups=cloudcredential.openshift.io,resources=credentialsrequests,verbs=create;delete;get;update

// Reconcile is called every time an update happens in a QuayRegistry object. It attempts to
// create all needed objects to get a quay instance running.
func (r *QuayRegistryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	regid := fmt.Sprintf("%s/%s", req.Namespace, req.Name)
	log := r.Log.WithValues("quayregistry", regid)
	log.Info("begin reconcile")

	var quay v1.QuayRegistry
	if err := r.Get(ctx, req.NamespacedName, &quay); err != nil {
		if errors.IsNotFound(err) {
			log.Info("`QuayRegistry` deleted")
			return ctrl.Result{}, nil
		}

		log.Error(err, "unable to retrieve QuayRegistry")
		return r.Requeue, nil
	}

	updatedQuay := quay.DeepCopy()
	updatedQuay.Status.ObservedGeneration = quay.Generation

	if v1.FlaggedForDeletion(updatedQuay) {
		return r.manageQuayDeletion(ctx, updatedQuay, log)
	}

	if v1.PostgresUpgradeRunning(updatedQuay) {
		return r.checkPostgresUpgradeStatus(ctx, updatedQuay, log)
	}

	if v1.MigrationsRunning(updatedQuay) {
		return r.checkMigrationStatus(ctx, updatedQuay, log)
	}

	if v1.NeedsBundleSecret(updatedQuay) {
		return r.createInitialBundleSecret(ctx, updatedQuay, log)
	}

	cbundle, err := r.GetConfigBundleSecret(ctx, updatedQuay)
	if err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			fmt.Sprintf("unable to get `configBundleSecret`: %s", err),
		)
	}

	quayContext := quaycontext.NewQuayRegistryContext()
	quayContext.SupportsRoutes = r.supportsRoutes

	if err := r.checkExternalTLSSecret(ctx, quayContext, updatedQuay, cbundle); err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			fmt.Sprintf("external TLS secret error: %s", err),
		)
	}

	r.checkManagedTLS(quayContext, cbundle)

	if err := r.checkClusterCAHash(ctx, quayContext, updatedQuay); err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			fmt.Sprintf("unable to check cluster CA certs: %s", err),
		)
	}

	resolvePostgresTLSSource(quayContext, updatedQuay)

	if err := r.checkManagedKeys(ctx, quayContext, updatedQuay); err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			fmt.Sprintf("unable to retrieve managed keys `Secret`: %s", err),
		)
	}

	if err := r.checkPostgresTLSSecrets(ctx, quayContext, updatedQuay); err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			fmt.Sprintf("PostgreSQL TLS secret error: %s", err),
		)
	}

	for _, pgKind := range []v1.ComponentKind{v1.ComponentPostgres, v1.ComponentClairPostgres} {
		if err := r.ensurePostgresServiceCAAnnotation(ctx, quayContext, updatedQuay, pgKind); err != nil {
			return r.reconcileWithCondition(
				ctx,
				&quay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonComponentCreationFailed,
				fmt.Sprintf("PostgreSQL service CA error: %s", err),
			)
		}
	}

	if err := parseServerHostname(quayContext, cbundle); err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			fmt.Sprintf("unable to parse SERVER_HOSTNAME from config: %s", err),
		)
	}

	if r.supportsRoutes {
		quayContext.SupportsRoutes = true

		routeIsUnmanaged := v1.ComponentIsExplicitlyDefined(updatedQuay.Spec.Components, v1.ComponentRoute) &&
			!v1.ComponentIsManaged(updatedQuay.Spec.Components, v1.ComponentRoute)
		userProvidedAll := quayContext.ServerHostname != "" && quayContext.TLSCert != nil

		needsProbe := !routeIsUnmanaged && !userProvidedAll
		if needsProbe {
			if err := r.ensureRouteDiscovery(ctx, quayContext, updatedQuay); err != nil {
				if goerrors.Is(err, errRouteProbeInProgress) {
					log.Info("route probe in progress, will retry")
					return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
				}
				return r.reconcileWithCondition(
					ctx,
					&quay,
					v1.ConditionTypeRolloutBlocked,
					metav1.ConditionTrue,
					v1.ConditionReasonRouteComponentDependencyError,
					fmt.Sprintf("could not check for `Routes` API: %s", err),
				)
			}
		}
	}

	fillServerHostname(quayContext, updatedQuay)

	osmanaged := v1.ComponentIsManaged(updatedQuay.Spec.Components, v1.ComponentObjectStorage)
	if err := r.checkObjectBucketClaimsAvailable(
		ctx, quayContext, updatedQuay,
	); err != nil && osmanaged {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonObjectStorageComponentDependencyError,
			fmt.Sprintf("error checking for object storage support: %s", err),
		)
	}

	r.checkManagedDatabaseReady(ctx, quayContext, updatedQuay)

	if err := r.checkBuildManagerAvailable(quayContext, cbundle); err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			fmt.Sprintf("could not check for build manager support: %s", err),
		)
	}

	if !v1.ComponentIsManaged(updatedQuay.Spec.Components, v1.ComponentTLS) {
		if err := r.checkTLSSecurityProfile(ctx, quayContext, cbundle); err != nil {
			return r.reconcileWithCondition(
				ctx,
				&quay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonConfigInvalid,
				fmt.Sprintf("unable to check TLS security profile: %s", err),
			)
		}
	}

	monmanaged := v1.ComponentIsManaged(updatedQuay.Spec.Components, v1.ComponentMonitoring)
	if err := r.checkMonitoringAvailable(ctx, quayContext); err != nil && monmanaged {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonMonitoringComponentDependencyError,
			fmt.Sprintf("could not check for monitoring support: %s", err),
		)
	}

	if err = v1.EnsureDefaultComponents(quayContext, updatedQuay); err != nil {
		log.Error(err, "could not ensure default `spec.components`")
		return r.Requeue, err
	}

	if v1.ComponentIsManaged(updatedQuay.Spec.Components, v1.ComponentCache) {
		if !v1.ComponentIsManaged(updatedQuay.Spec.Components, v1.ComponentRedis) {
			return r.reconcileWithCondition(
				ctx,
				&quay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonCacheComponentDependencyError,
				"cache set as managed, but redis is unmanaged",
			)
		}
	}

	if err := v1.ValidateOverrides(updatedQuay); err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonComponentOverrideInvalid,
			fmt.Sprintf("invalid overrides: %s", err),
		)
	}

	if !v1.ComponentsMatch(quay.Spec.Components, updatedQuay.Spec.Components) {
		log.Info("updating QuayRegistry `spec.components` to include defaults")
		if err = r.Update(ctx, updatedQuay); err != nil {
			log.Error(err, "failed to update `spec.components` to include defaults")
		}
		return r.Requeue, nil
	}

	if _, ok := cbundle.Data["config.yaml"]; !ok {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			fmt.Sprintf(
				"configBundleSecret %q does not contain a config.yaml key",
				quay.Spec.ConfigBundleSecret,
			),
		)
	}

	var usercfg map[string]interface{}
	if err = yaml.Unmarshal(cbundle.Data["config.yaml"], &usercfg); err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			err.Error(),
		)
	}
	if usercfg == nil {
		usercfg = make(map[string]interface{})
	}

	if !kustomize.ProgrammaticBootstrapEnabled(usercfg) {
		if err := r.cleanupProgrammaticBootstrapTokenResources(ctx, updatedQuay, log); err != nil {
			log.Error(err, "could not clean up stale programmatic bootstrap token resources, continuing reconciliation")
		}
	}

	if err := kustomize.ValidateProgrammaticBootstrapConfig(usercfg); err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			err.Error(),
		)
	}

	stsUserConfig := usercfg
	if strings.TrimSpace(os.Getenv("ROLEARN")) != "" &&
		!v1.ComponentIsManaged(updatedQuay.Spec.Components, v1.ComponentObjectStorage) {
		stsBundle, err := middleware.FlattenSecret(cbundle)
		if err != nil {
			return r.reconcileWithCondition(
				ctx,
				&quay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonConfigInvalid,
				fmt.Sprintf("unable to inspect flattened config for STS: %s", err),
			)
		}
		var flattenedCfg map[string]interface{}
		if err := yaml.Unmarshal(stsBundle.Data["config.yaml"], &flattenedCfg); err != nil {
			return r.reconcileWithCondition(
				ctx,
				&quay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonConfigInvalid,
				fmt.Sprintf("unable to parse flattened config for STS: %s", err),
			)
		}
		if flattenedCfg == nil {
			flattenedCfg = make(map[string]interface{})
		}
		stsUserConfig = flattenedCfg
	}

	stsErr := r.checkSTSCapability(ctx, quayContext, updatedQuay, stsUserConfig)
	if stsErr != nil {
		reason := v1.ConditionReasonConfigInvalid
		if goerrors.Is(stsErr, errSTSConflictingCredentials) {
			reason = v1.ConditionReasonConflictingCredentials
		}
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			reason,
			stsErr.Error(),
		)
	}

	if !quayContext.StorageSTSEnabled {
		if err := r.cleanupCredentialsRequest(ctx, updatedQuay); err != nil {
			return r.reconcileWithCondition(
				ctx,
				&quay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonCredentialRequestNotProvisioned,
				fmt.Sprintf("unable to clean up STS credential request: %s", err),
			)
		}
	}

	if quayContext.StorageSTSEnabled {
		result, err := r.ensureCredentialsRequest(ctx, quayContext, updatedQuay)
		if err != nil {
			return r.reconcileWithCondition(
				ctx,
				&quay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonCredentialRequestNotProvisioned,
				fmt.Sprintf("STS credential request error: %s", err),
			)
		}
		if !quayContext.STSCredentialProvisioned {
			return result, nil
		}
	}

	updatedQuay.Status.Conditions = v1.RemoveCondition(
		updatedQuay.Status.Conditions, v1.ConditionTypeRolloutBlocked,
	)

	if err := r.hasNecessaryConfig(quay, cbundle.Data); err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonConfigInvalid,
			err.Error(),
		)
	}

	readOnlyIntent, readOnlyDecision := r.prepareReadOnlyLifecycle(ctx, updatedQuay, quayContext, usercfg, cbundle, log)
	if readOnlyDecision.Stop || readOnlyDecision.Err != nil {
		return readOnlyDecision.Result, readOnlyDecision.Err
	}

	if !quayContext.ReadOnlyDeferUpgrade {
		// Populate the QuayContext with whether or not the QuayRegistry needs an upgrade.
		// This helper can scale database Deployments down, so read-only deferral must be
		// decided before it runs.
		if v1.ComponentIsManaged(updatedQuay.Spec.Components, v1.ComponentPostgres) {
			err, scaledDown := r.checkNeedsPostgresUpgradeForComponent(ctx, quayContext, updatedQuay, v1.ComponentPostgres)
			if err != nil {
				return r.reconcileWithCondition(
					ctx,
					&quay,
					v1.ConditionTypeRolloutBlocked,
					metav1.ConditionTrue,
					v1.ConditionReasonPostgresUpgradeFailed,
					fmt.Sprintf("error checking for pg upgrade: %s", err),
				)
			}
			if !scaledDown {
				return r.Requeue, nil
			}
		}

		if v1.ComponentIsManaged(updatedQuay.Spec.Components, v1.ComponentClairPostgres) {
			err, scaledDown := r.checkNeedsPostgresUpgradeForComponent(ctx, quayContext, updatedQuay, v1.ComponentClairPostgres)
			if err != nil {
				return r.reconcileWithCondition(
					ctx,
					&quay,
					v1.ConditionTypeRolloutBlocked,
					metav1.ConditionTrue,
					v1.ConditionReasonPostgresUpgradeFailed,
					fmt.Sprintf("error checking for pg upgrade: %s", err),
				)
			}
			if !scaledDown {
				return r.Requeue, nil
			}
		}
	}

	log.Info("inflating QuayRegistry into Kubernetes objects")
	deploymentObjects, err := kustomize.Inflate(
		quayContext, updatedQuay, cbundle, log, r.SkipResourceRequests,
	)
	if err != nil {
		return r.reconcileWithCondition(
			ctx,
			&quay,
			v1.ConditionTypeRolloutBlocked,
			metav1.ConditionTrue,
			v1.ConditionReasonComponentCreationFailed,
			fmt.Sprintf("could not inflate kubernetes objects: %s", err),
		)
	}

	// Identify the current rendered config secret that the loop below will
	// create/update so we can exclude it from the cleanup list.
	configSecretPrefix := updatedQuay.GetName() + "-quay-config-secret"
	var currentConfigSecretName string
	for _, obj := range deploymentObjects {
		if obj.GetObjectKind().GroupVersionKind().Kind != "Secret" {
			continue
		}
		if strings.HasPrefix(obj.GetName(), configSecretPrefix) {
			currentConfigSecretName = obj.GetName()
			break
		}
	}

	// Collect rendered config secrets that already exist in the namespace.
	// GetOldConfigBundleSecrets returns ALL rendered secrets (it cannot
	// distinguish the current one from truly old ones), so we filter out
	// the secret that the createOrUpdateObject loop will create/update.
	// Deletion is deferred until after the loop and gated on the quay-app
	// Deployment rollout being complete (see PROJQUAY-9157).
	previousSecrets, err := r.GetOldConfigBundleSecrets(ctx, updatedQuay)
	if err != nil {
		if !errors.IsNotFound(err) {
			return r.reconcileWithCondition(
				ctx,
				&quay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonConfigInvalid,
				fmt.Sprintf("could not get previous config bundle secrets: %s", err),
			)
		}
	}
	if currentConfigSecretName == "" {
		log.Info("could not identify current rendered config secret in inflated objects, deferring old config secret cleanup")
		previousSecrets = nil
	} else {
		filtered := make([]corev1.Secret, 0, len(previousSecrets))
		for _, s := range previousSecrets {
			if s.Name != currentConfigSecretName {
				filtered = append(filtered, s)
			}
		}
		previousSecrets = filtered
	}

	// When managed object storage is pending initialization (OBC not yet
	// bound) or managed databases are not yet ready, defer creating
	// dependent Deployments and Jobs. Infrastructure deployments (postgres,
	// clair-postgres, redis) are always created so they can start up.
	deferWorkloads := (osmanaged && !quayContext.ObjectStorageInitialized) ||
		!quayContext.DatabaseInitialized ||
		!quayContext.ClairDatabaseInitialized

	log.Info("workload deferral decision",
		"deferWorkloads", deferWorkloads,
		"objectStorageInitialized", quayContext.ObjectStorageInitialized,
		"objectStorageManaged", osmanaged,
		"databaseInitialized", quayContext.DatabaseInitialized,
		"clairDatabaseInitialized", quayContext.ClairDatabaseInitialized,
	)

	for _, obj := range filterDeferredWorkloads(kustomize.EnsureCreationOrder(deploymentObjects), deferWorkloads) {
		// For metrics and dashboards to work, we need to deploy the Grafana ConfigMap
		// in the `openshift-config-managed` namespace and add the label
		// `openshift.io/cluster-monitoring: true` to the registry namespace
		if quayContext.SupportsMonitoring && isGrafanaConfigMap(obj) {
			obj.SetNamespace(grafanaDashboardConfigNamespace)
			if err = updateGrafanaDashboardData(obj, updatedQuay); err != nil {
				return r.reconcileWithCondition(
					ctx,
					&quay,
					v1.ConditionTypeRolloutBlocked,
					metav1.ConditionTrue,
					v1.ConditionReasonMonitoringComponentDependencyError,
					fmt.Sprintf("unable to update title on Grafana %s", err),
				)
			}
		}

		requeue, err := r.createOrUpdateObject(ctx, obj, quay, log)
		if err != nil {
			return r.reconcileWithCondition(
				ctx,
				&quay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonComponentCreationFailed,
				fmt.Sprintf("error creating/updating object %s %s: %s", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err.Error()),
			)
		}
		if requeue {
			return r.Requeue, nil
		}
	}

	if quayContext.SupportsMonitoring {
		if err := r.patchNamespaceForMonitoring(ctx, quay); err != nil {
			return r.reconcileWithCondition(
				ctx,
				updatedQuay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonMonitoringComponentDependencyError,
				err.Error(),
			)
		}
	}

	// Delete old rendered config secrets, but only once the quay-app Deployment has
	// fully rolled out. This ensures every running pod has successfully mounted the
	// new secret before we remove the old one, eliminating the FailedMount warning
	// described in PROJQUAY-9157.
	if len(previousSecrets) > 0 {
		rolledOut, err := r.quayAppDeploymentRolledOut(ctx, updatedQuay)
		if err != nil {
			log.Error(err, "could not check quay-app rollout status, deferring old config secret cleanup")
		} else if !rolledOut {
			log.Info("quay-app rollout in progress, deferring old config secret cleanup")
		} else {
			if err := r.cleanupPreviousSecrets(log, ctx, &quay, previousSecrets); err != nil {
				return r.reconcileWithCondition(
					ctx,
					&quay,
					v1.ConditionTypeRolloutBlocked,
					metav1.ConditionTrue,
					v1.ConditionReasonConfigInvalid,
					fmt.Sprintf("could not remove previous config bundle secret: %s", err),
				)
			}
		}
	}

	readOnlyDecision = r.observeReadOnlyLifecycle(ctx, updatedQuay, quayContext, readOnlyIntent, cbundle, log)
	if readOnlyDecision.Stop || readOnlyDecision.Err != nil {
		return readOnlyDecision.Result, readOnlyDecision.Err
	}

	rolloutBlocked := v1.GetCondition(
		updatedQuay.Status.Conditions,
		v1.ConditionTypeRolloutBlocked,
	)
	if rolloutBlocked != nil {
		invalid := rolloutBlocked.Reason == v1.ConditionReasonConfigInvalid
		if invalid && rolloutBlocked.Status == metav1.ConditionTrue {
			return r.reconcileWithCondition(
				ctx,
				updatedQuay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonConfigInvalid,
				rolloutBlocked.Message,
			)
		}
	}

	if err := r.updateWithCondition(
		ctx,
		updatedQuay,
		v1.ConditionTypeRolloutBlocked,
		metav1.ConditionFalse,
		v1.ConditionReasonComponentsCreationSuccess,
		"All objects created/updated successfully",
	); err != nil {
		log.Error(err, "failed to update `conditions` of `QuayRegistry`")
		return r.Requeue, nil
	}

	if osmanaged && !quayContext.ObjectStorageInitialized {
		r.Log.Info("requeuing to populate values for managed component: `objectstorage`")
		return r.Requeue, nil
	}

	if !quayContext.DatabaseInitialized || !quayContext.ClairDatabaseInitialized {
		r.Log.Info("requeuing to wait for managed database(s) to become ready")
		return r.Requeue, nil
	}

	upToDate := v1.EnsureRegistryEndpoint(quayContext, updatedQuay, usercfg)
	if !upToDate {
		if err = r.Status().Update(ctx, updatedQuay); err != nil {
			log.Error(err, "failed to update `registryEndpoint` of `QuayRegistry`")
			return r.Requeue, nil
		}
	}

	// if postgres needs to be updated, then we need to wait until the upgrade job
	if !quayContext.ReadOnlyDeferUpgrade && (quayContext.NeedsPgUpgrade || quayContext.NeedsClairPgUpgrade) {
		if err := r.updateWithCondition(
			ctx,
			updatedQuay,
			v1.ConditionComponentsCreated,
			metav1.ConditionFalse,
			v1.ConditionReasonPostgresUpgradeInProgress,
			"running postgres update operations",
		); err != nil {
			log.Error(err, "failed to update `conditions` of `QuayRegistry`")
		}
		return r.Requeue, nil
	}

	// if the version differ then it means that the operator was upgraded and we need
	// to wait until the database upgrade job finishes. sets a condition here and
	// returns.
	if !quayContext.ReadOnlyDeferUpgrade && updatedQuay.Status.CurrentVersion != v1.QuayVersionCurrent {
		if err := r.updateWithCondition(
			ctx,
			updatedQuay,
			v1.ConditionComponentsCreated,
			metav1.ConditionFalse,
			v1.ConditionReasonMigrationsInProgress,
			"running database migrations",
		); err != nil {
			log.Error(err, "failed to update `conditions` of `QuayRegistry`")
		}
		return r.Requeue, nil
	}

	if !controllerutil.ContainsFinalizer(updatedQuay, quayOperatorFinalizer) {
		controllerutil.AddFinalizer(updatedQuay, quayOperatorFinalizer)
		if err := r.Update(ctx, updatedQuay); err != nil {
			return r.Requeue, err
		}
	}

	// when we get to this point all objects were created as expected and we can safely
	// increase our reconcile delay.
	return ctrl.Result{RequeueAfter: time.Minute}, nil
}

// hasNecessaryConfig checks every component has been provided with a proper configuration. For
// instance if redis is unmanaged the user provided configuration must contain a custom redis
// config otherwise we may render an invalid quay deployment.
func (r *QuayRegistryReconciler) hasNecessaryConfig(
	quay v1.QuayRegistry, cfg map[string][]byte,
) error {
	for _, cmp := range quay.Spec.Components {
		// When using an external TLS secret via secretRef, the config bundle won't
		// contain ssl.cert/ssl.key — skip the TLS config bundle check.
		if cmp.Kind == v1.ComponentTLS && cmp.SecretRef != nil {
			continue
		}

		hascfg, err := kustomize.ContainsComponentConfig(cfg, cmp)
		if err != nil {
			return fmt.Errorf("unable to verify component config: %w", err)
		}

		if cmp.Managed {
			// if the user has not provided config for a managed component or if the
			// managed component supports custom config even when managed we are ok.
			// if the component is marked as managed but the user has provided config
			// for it (in config bundle secret) then we have a problem.
			if !hascfg || v1.ComponentSupportsConfigWhenManaged(cmp) {
				continue
			}

			return fmt.Errorf(
				"%s component marked as managed, but `configBundleSecret` "+
					"contains required fields",
				cmp.Kind,
			)
		}

		// if the unmanaged component has been provided with proper config we can move
		// on as we already have everything we need.
		if hascfg {
			continue
		}

		// if user miss a configuration for an required component we fail.
		if v1.RequiredComponent(cmp.Kind) {
			return fmt.Errorf(
				"required component `%s` marked as unmanaged, but "+
					"`configBundleSecret` is missing necessary fields",
				cmp.Kind,
			)
		}

		// if we got here then it means the user has not provided configuration and
		// the copmonent is optional. almost all components support this scenario, the
		// exception is clairpostgres, this component can't be render correctly if clair
		// is set as managed but no database configuration has been provided to it.
		managedclair := v1.ComponentIsManaged(quay.Spec.Components, v1.ComponentClair)
		if cmp.Kind == v1.ComponentClairPostgres && managedclair {
			return fmt.Errorf(
				"clairpostgres component unmanaged but no clair postgres " +
					"config provided",
			)
		}
	}
	return nil
}

// updateGrafanaDashboardData parses the Grafana Dashboard ConfigMap and updates the title and
// labels to filter the query by
func updateGrafanaDashboardData(obj client.Object, quay *v1.QuayRegistry) error {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok {
		return fmt.Errorf("unable to cast object to ConfigMap type")
	}

	config := cm.Data[quayDashboardJSONKey]

	title := fmt.Sprintf("Quay - %s - %s", quay.GetNamespace(), quay.GetName())
	config, err := sjson.Set(config, grafanaTitleJSONPath, title)
	if err != nil {
		return err
	}

	if config, err = sjson.Set(
		config, grafanaNamespaceFilterJSONPath, quay.GetNamespace(),
	); err != nil {
		return err
	}

	// Also set the current value for namespace variable (required for Grafana to apply the variable)
	if config, err = sjson.Set(
		config, grafanaNamespaceCurrentFilterJSONPath, quay.GetNamespace(),
	); err != nil {
		return err
	}

	// Set the query field for namespace variable (Grafana uses this for type: custom)
	if config, err = sjson.Set(
		config, grafanaNamespaceQueryJSONPath, quay.GetNamespace(),
	); err != nil {
		return err
	}

	metricsServiceName := fmt.Sprintf("%s-quay-metrics", quay.GetName())
	config, err = sjson.Set(config, grafanaServiceFilterJSONPath, metricsServiceName)
	if err != nil {
		return err
	}

	// Also set the current value for service variable (required for Grafana to apply the variable)
	config, err = sjson.Set(config, grafanaServiceCurrentFilterJSONPath, metricsServiceName)
	if err != nil {
		return err
	}

	// Set the query field for service variable (Grafana uses this for type: custom)
	config, err = sjson.Set(config, grafanaServiceQueryJSONPath, metricsServiceName)
	if err != nil {
		return err
	}

	// Replace $namespace and $service placeholders directly in all panel expressions
	// This is required because OpenShift Console doesn't substitute custom type variables
	config = strings.ReplaceAll(config, "$namespace", quay.GetNamespace())
	config = strings.ReplaceAll(config, "$service", metricsServiceName)

	cm.Data[quayDashboardJSONKey] = config
	return nil
}

// isGrafanaConfigMap checks if an Object is the Grafana ConfigMap used in the monitoring
// component.
func isGrafanaConfigMap(obj client.Object) bool {
	if !strings.HasSuffix(obj.GetName(), grafanaDashboardConfigMapNameSuffix) {
		return false
	}

	gvk := obj.GetObjectKind().GroupVersionKind()
	return gvk.Version == "v1" && gvk.Kind == "ConfigMap"
}

func encode(value interface{}) []byte {
	yamlified, _ := yaml.Marshal(value)

	return yamlified
}

func convertHpaToV2beta2(hpa *autoscalingv2.HorizontalPodAutoscaler) (*autoscalingv2beta2.HorizontalPodAutoscaler, error) {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(hpa)
	if err != nil {
		return nil, err
	}

	u := &unstructured.Unstructured{Object: m}
	u.SetAPIVersion("autoscaling/v2beta2")

	v2beta2hpa := &autoscalingv2beta2.HorizontalPodAutoscaler{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, v2beta2hpa); err != nil {
		return nil, err
	}

	return v2beta2hpa, nil
}

func (r *QuayRegistryReconciler) createOrUpdateObject(
	ctx context.Context, obj client.Object, quay v1.QuayRegistry, log logr.Logger,
) (bool, error) {
	gvk := obj.GetObjectKind().GroupVersionKind()
	log = log.WithValues("kind", gvk.Kind, "name", obj.GetName())
	log.Info("creating/updating object")

	// we set the owner in the object except when it belongs to a different namespace,
	// on this case we have only the grafana dashboard that lives in another place.
	obj = v1.EnsureOwnerReference(&quay, obj)
	if isGrafanaConfigMap(obj) {
		var err error
		if obj, err = v1.RemoveOwnerReference(&quay, obj); err != nil {
			log.Error(err, "could not remove `ownerReferences` from grafana config")
			return false, err
		}
	}

	jobGVK := schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}
	if gvk == jobGVK {
		// Check if an existing Job with this name is still running or already
		// completed. Jobs are immutable so we normally delete+recreate, but we
		// must not recreate a Job that is active or has already succeeded —
		// the migrations are not idempotent and a second run will fail.
		//
		// Exception: during an operator upgrade (CurrentVersion != QuayVersionCurrent),
		// a succeeded Job from the previous version must be deleted and recreated
		// so the new version's migrations can run.
		var existingJob batchv1.Job
		jobKey := types.NamespacedName{
			Name:      obj.GetName(),
			Namespace: obj.GetNamespace(),
		}
		if err := r.Get(ctx, jobKey, &existingJob); err == nil {
			if existingJob.Status.Succeeded >= 1 {
				if quay.Status.CurrentVersion == v1.QuayVersionCurrent {
					log.Info("immutable resource already completed successfully, skipping recreation")
					return false, nil
				}
				log.Info("upgrade in progress, deleting old succeeded job for recreation",
					"currentVersion", quay.Status.CurrentVersion,
					"targetVersion", v1.QuayVersionCurrent,
				)
			}
			if existingJob.Status.Active >= 1 {
				log.Info("immutable resource is still running, skipping recreation")
				return false, nil
			}
		}

		propagationPolicy := metav1.DeletePropagationForeground
		opts := &client.DeleteOptions{
			PropagationPolicy: &propagationPolicy,
		}

		if err := r.Delete(ctx, obj, opts); err != nil && !errors.IsNotFound(err) {
			log.Error(err, "failed to delete immutable resource")
			return false, err
		}

		if err := r.Create(ctx, obj); err != nil {
			if errors.IsAlreadyExists(err) {
				log.Info("immutable resource still being deleted, will requeue")
				return true, nil
			}
			log.Error(err, "failed to create immutable resource")
			return false, err
		}

		log.Info("successfully (re)created immutable resource")
		return false, nil
	}

	hpaGVK := schema.GroupVersionKind{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscaler"}

	opts := []client.PatchOption{
		client.ForceOwnership,
		client.FieldOwner("quay-operator"),
	}
	if err := r.clearRollingUpdateForRecreate(ctx, obj, log); err != nil {
		return false, err
	}

	if route, ok := obj.(*routev1.Route); ok {
		handled, requeue, err := r.recreateRouteOnHostChange(ctx, route, &quay, log)
		if err != nil {
			return false, err
		}
		if handled {
			return requeue, nil
		}
	}

	err := r.Patch(ctx, obj, client.Apply, opts...)
	rdferr := &apiutil.ErrResourceDiscoveryFailed{}
	if goerrors.As(err, &rdferr) && gvk == hpaGVK {
		var hpa *autoscalingv2beta2.HorizontalPodAutoscaler
		hpa, err = convertHpaToV2beta2(obj.(*autoscalingv2.HorizontalPodAutoscaler))
		if err != nil {
			return false, err
		}
		err = r.Patch(ctx, hpa, client.Apply, opts...)
	}
	if err != nil {
		log.Error(err, "failed to create/update object")
		return false, err
	}

	log.Info("finished creating/updating object")
	return false, nil
}

// recreateRouteOnHostChange replaces the existing Route with a new one when
// its spec.host differs from the desired host. The host of an existing Route
// is never changed in place.
//
// The OpenShift router gives a host claimed by several Routes to the oldest one.
// Changing spec.host in place keeps the Route's original creation time, so a
// host taken from the user-supplied config (SERVER_HOSTNAME, BUILDMAN_HOSTNAME)
// could take over a host that a newer Route in another namespace already holds.
// A newly created Route is never older than an existing claim, so the router
// rejects a contested host instead (HostAlreadyClaimed).
//
// When handled is true the caller must not apply the Route in this pass: the
// Route was recreated, or the old one is still being removed and requeue is
// true. When handled is false the host is unchanged (or there is no Route yet)
// and the normal apply is safe.
func (r *QuayRegistryReconciler) recreateRouteOnHostChange(
	ctx context.Context, desired *routev1.Route, quay *v1.QuayRegistry, log logr.Logger,
) (handled bool, requeue bool, err error) {
	if desired.Spec.Host == "" {
		return false, false, nil
	}

	// Read from the API server, not the cache: a stale cached copy could miss
	// the Route, a host change or a finalizer, and let the apply below change
	// the host of an old Route.
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var existing routev1.Route
	if err := reader.Get(ctx, client.ObjectKeyFromObject(desired), &existing); err != nil {
		if errors.IsNotFound(err) {
			return false, false, nil
		}
		return false, false, err
	}

	if existing.Spec.Host == desired.Spec.Host {
		return false, false, nil
	}

	// Only replace a Route this QuayRegistry owns. Applying over a Route owned
	// by someone else would change its host in place, so refuse instead.
	if !v1.Owns(*quay, &existing) {
		return true, false, fmt.Errorf(
			"route %s/%s is not owned by QuayRegistry %s, refusing to change its host",
			existing.Namespace, existing.Name, quay.GetName(),
		)
	}

	if existing.DeletionTimestamp != nil {
		log.Info("route with old host is still being deleted, will requeue")
		return true, true, nil
	}

	// Make sure the new Route would be accepted (host format, webhooks,
	// routes/custom-host permission) before removing the old one, so a bad
	// host leaves the registry with its old Route instead of none.
	probe := desired.DeepCopy()
	probe.Name = ""
	probe.GenerateName = desired.Name + "-"
	probe.ResourceVersion = ""
	probe.UID = ""
	if err := r.Create(ctx, probe, client.DryRunAll, client.FieldOwner("quay-operator")); err != nil {
		log.Error(err, "new route would be rejected, keeping the existing route", "newHost", desired.Spec.Host)
		return true, false, fmt.Errorf("route with host %q would be rejected: %w", desired.Spec.Host, err)
	}

	log.Info(
		"route host changed, recreating route",
		"oldHost", existing.Spec.Host,
		"newHost", desired.Spec.Host,
	)

	// The UID precondition makes sure only the Route that was read is deleted.
	uid := existing.UID
	err = r.Delete(ctx, &existing, client.Preconditions{UID: &uid})
	switch {
	case err == nil, errors.IsNotFound(err):
	case errors.IsConflict(err):
		log.Info("route changed while recreating it, will requeue")
		return true, true, nil
	default:
		log.Error(err, "failed to delete route with old host")
		return true, false, err
	}

	// Create, never apply: if the old Route still exists (for example a
	// finalizer keeps it terminating), Create fails instead of changing the
	// host of the old Route.
	fresh := desired.DeepCopy()
	fresh.ResourceVersion = ""
	fresh.UID = ""
	if err := r.Create(ctx, fresh, client.FieldOwner("quay-operator")); err != nil {
		if errors.IsAlreadyExists(err) {
			log.Info("route with old host is still being deleted, will requeue")
			return true, true, nil
		}
		log.Error(err, "failed to create route with new host")
		return true, false, err
	}

	log.Info("recreated route with new host")
	return true, false, nil
}

func (r *QuayRegistryReconciler) clearRollingUpdateForRecreate(ctx context.Context, obj client.Object, log logr.Logger) error {
	dep, ok := obj.(*appsv1.Deployment)
	if !ok || dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		return nil
	}

	var current appsv1.Deployment
	key := types.NamespacedName{Name: dep.GetName(), Namespace: dep.GetNamespace()}
	if err := r.Get(ctx, key, &current); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if current.Spec.Strategy.RollingUpdate == nil {
		return nil
	}

	patch := client.RawPatch(
		types.MergePatchType,
		[]byte(`{"spec":{"strategy":{"type":"Recreate","rollingUpdate":null}}}`),
	)
	if err := r.Patch(ctx, &current, patch); err != nil {
		log.Error(err, "failed to clear rollingUpdate before applying Recreate deployment strategy")
		return err
	}
	return nil
}

func (r *QuayRegistryReconciler) updateWithCondition(
	ctx context.Context,
	quay *v1.QuayRegistry,
	ctype v1.ConditionType,
	cstatus metav1.ConditionStatus,
	reason v1.ConditionReason,
	msg string,
) error {
	eventType := conditionEventType(ctype, cstatus, reason)
	return r.updateWithConditionEventType(ctx, quay, ctype, cstatus, reason, msg, eventType, true)
}

func conditionEventType(ctype v1.ConditionType, cstatus metav1.ConditionStatus, reason v1.ConditionReason) string {
	if cstatus == metav1.ConditionTrue {
		return corev1.EventTypeWarning
	}
	if ctype == v1.ConditionComponentsCreated {
		switch reason {
		case v1.ConditionReasonPostgresUpgradeFailed,
			v1.ConditionReasonMigrationsFailed,
			v1.ConditionReasonMigrationsJobMissing:
			return corev1.EventTypeWarning
		}
	}
	return corev1.EventTypeNormal
}

func (r *QuayRegistryReconciler) updateWithConditionEventType(
	ctx context.Context,
	quay *v1.QuayRegistry,
	ctype v1.ConditionType,
	cstatus metav1.ConditionStatus,
	reason v1.ConditionReason,
	msg string,
	eventType string,
	emitEvent bool,
) error {
	condition := v1.Condition{
		Type:               ctype,
		Status:             cstatus,
		Reason:             reason,
		Message:            msg,
		LastUpdateTime:     metav1.Now(),
		LastTransitionTime: metav1.Now(),
	}

	quay.Status.Conditions = v1.SetCondition(quay.Status.Conditions, condition)
	quay.Status.LastUpdate = time.Now().UTC().String()

	if emitEvent && r.EventRecorder != nil {
		r.EventRecorder.Event(quay, eventType, string(reason), msg)
	}

	return r.Status().Update(ctx, quay)
}

func (r *QuayRegistryReconciler) updateReadOnlyCondition(
	ctx context.Context,
	quay *v1.QuayRegistry,
	status metav1.ConditionStatus,
	reason v1.ConditionReason,
	msg string,
) error {
	existing := v1.GetCondition(quay.Status.Conditions, v1.ConditionTypeReadOnly)
	if existing != nil &&
		existing.Status == status &&
		existing.Reason == reason &&
		existing.Message == msg {
		return nil
	}

	eventType := readOnlyEventType(status, reason)
	return r.updateWithConditionEventType(
		ctx,
		quay,
		v1.ConditionTypeReadOnly,
		status,
		reason,
		msg,
		eventType,
		true,
	)
}

func readOnlyEventType(status metav1.ConditionStatus, reason v1.ConditionReason) string {
	switch reason {
	case v1.ConditionReasonReadOnlyActive,
		v1.ConditionReasonReadOnlyDisabled,
		v1.ConditionReasonReadOnlyTransitioning,
		v1.ConditionReasonReadOnlyDeferred:
		return corev1.EventTypeNormal
	default:
		return corev1.EventTypeWarning
	}
}

func (r *QuayRegistryReconciler) cleanupPreviousSecrets(log logr.Logger, ctx context.Context, quay *v1.QuayRegistry, previousSecrets []corev1.Secret) error {
	log.Info("deleting old objects")
	if len(previousSecrets) == 0 {
		log.Info("no previous config bundle secrets to delete")
		return nil
	} else {
		log.Info("found previous config bundle secrets", "count", len(previousSecrets))
	}

	log.Info("deleting previous config bundle secrets")
	for _, secret := range previousSecrets {
		if err := r.Delete(ctx, &secret); err != nil {
			log.Error(err, "failed to delete previous config bundle secret")
			return r.updateWithCondition(
				ctx,
				quay,
				v1.ConditionTypeRolloutBlocked,
				metav1.ConditionTrue,
				v1.ConditionReasonComponentCreationFailed,
				fmt.Sprintf("could not delete previous config bundle secret: %s", err),
			)
		}

		// print thee secret name that has been cleaned up
		log.Info("cleaned up unused config bundle secret", "name", secret.Name)
	}

	return nil
}

// reconcileWithCondition sets the given condition on the `QuayRegistry` and returns a reconcile
// result rescheduling the next loop.
func (r *QuayRegistryReconciler) reconcileWithCondition(
	ctx context.Context,
	quay *v1.QuayRegistry,
	ctype v1.ConditionType,
	cstatus metav1.ConditionStatus,
	reason v1.ConditionReason,
	msg string,
) (ctrl.Result, error) {
	err := r.updateWithCondition(ctx, quay, ctype, cstatus, reason, msg)
	return r.Requeue, err
}

// SetupWithManager initializes the controller manager
func (r *QuayRegistryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// FIXME: Can we do this in the `init()` function in `main.go`...?
	if err := routev1.AddToScheme(mgr.GetScheme()); err != nil {
		r.Log.Error(err, "Failed to add OpenShift `Route` API to scheme")

		return err
	}
	if err := configv1.Install(mgr.GetScheme()); err != nil {
		r.Log.Error(err, "Failed to add OpenShift `config` API to scheme")
		return err
	}

	// Detect Route API availability once at startup via RESTMapper (zero side effects).
	_, err := mgr.GetRESTMapper().RESTMapping(
		schema.GroupKind{Group: "route.openshift.io", Kind: "Route"},
	)
	r.supportsRoutes = (err == nil)
	if r.supportsRoutes {
		r.Log.Info("Route API detected at startup")
	} else {
		r.Log.Info("Route API not available, running in non-OpenShift mode")
	}

	_, err = mgr.GetRESTMapper().RESTMapping(
		schema.GroupKind{Group: "cloudcredential.openshift.io", Kind: "CredentialsRequest"},
	)
	r.supportsCredentialsRequest = (err == nil)
	if r.supportsCredentialsRequest {
		r.Log.Info("CredentialsRequest API detected at startup")
	} else {
		r.Log.Info("CredentialsRequest API not available, STS support disabled")
	}

	genChanged := builder.WithPredicates(predicate.GenerationChangedPredicate{})
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.QuayRegistry{}, genChanged).
		Owns(&appsv1.Deployment{}, genChanged).
		Owns(&batchv1.Job{}, genChanged).
		Owns(&corev1.Service{}, genChanged).
		Owns(&corev1.Secret{}, genChanged).
		Owns(&corev1.ConfigMap{}, genChanged).
		Owns(&corev1.PersistentVolumeClaim{}, genChanged).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.findQuayRegistriesForSecret),
			builder.WithPredicates(r.externalTLSSecretPredicate()),
		).
		Complete(r)
}

// findQuayRegistriesForSecret maps a Secret event to reconcile requests for QuayRegistries
// that reference the Secret via spec.tls.secretRef.
func (r *QuayRegistryReconciler) findQuayRegistriesForSecret(
	ctx context.Context, obj client.Object,
) []reconcile.Request {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return nil
	}

	var registries v1.QuayRegistryList
	if err := r.List(ctx, &registries, &client.ListOptions{
		Namespace: secret.GetNamespace(),
	}); err != nil {
		r.Log.Error(err, "unable to list QuayRegistries for Secret watch")
		return nil
	}

	var requests []reconcile.Request
	for _, reg := range registries.Items {
		req := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      reg.GetName(),
				Namespace: reg.GetNamespace(),
			},
		}

		if secretRef := v1.GetTLSSecretRef(reg.Spec.Components); secretRef != nil && secretRef.Name == secret.GetName() {
			requests = append(requests, req)
			continue
		}

		for _, component := range reg.Spec.Components {
			if component.Overrides != nil && component.Overrides.TLS != nil &&
				component.Overrides.TLS.SecretRef != nil &&
				component.Overrides.TLS.SecretRef.Name == secret.GetName() {
				requests = append(requests, req)
				break
			}
		}
	}
	return requests
}

// externalTLSSecretPredicate returns a predicate that only triggers reconciliation when
// a Secret's data changes, or on create/delete events.
func (r *QuayRegistryReconciler) externalTLSSecretPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSecret, ok1 := e.ObjectOld.(*corev1.Secret)
			newSecret, ok2 := e.ObjectNew.(*corev1.Secret)
			if !ok1 || !ok2 {
				return false
			}
			return !maps.EqualFunc(oldSecret.Data, newSecret.Data, bytes.Equal)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return true
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return false
		},
	}
}

// patchNamespaceForMonitoring adds a few labels to the namespace, these labels are
// required to enable monitoring to "observer" the given namespace.
func (r *QuayRegistryReconciler) patchNamespaceForMonitoring(
	ctx context.Context, quay v1.QuayRegistry,
) error {
	nsn := types.NamespacedName{
		Name: quay.GetNamespace(),
	}

	var ns corev1.Namespace
	if err := r.Get(ctx, nsn, &ns); err != nil {
		return err
	}

	updatedNs := ns.DeepCopy()
	labels := make(map[string]string)
	for k, v := range updatedNs.Labels {
		labels[k] = v
	}

	if val := labels[clusterMonitoringLabelKey]; val == "true" {
		return nil
	}

	labels[clusterMonitoringLabelKey] = "true"
	labels[quayOperatorManagedLabelKey] = "true"
	updatedNs.Labels = labels

	patch := client.MergeFrom(&ns)
	return r.Patch(ctx, updatedNs, patch)
}

func (r *QuayRegistryReconciler) cleanupNamespaceLabels(ctx context.Context, quay *v1.QuayRegistry) error {
	var ns corev1.Namespace
	err := r.Get(ctx, types.NamespacedName{Name: quay.GetNamespace()}, &ns)
	if err != nil {
		return err
	}

	var quayRegistryList v1.QuayRegistryList
	listOps := client.ListOptions{
		Namespace: quay.GetNamespace(),
	}

	if err := r.List(ctx, &quayRegistryList, &listOps); err != nil {
		return err
	}

	if ns.Labels != nil && ns.Labels[quayOperatorManagedLabelKey] != "" && len(quayRegistryList.Items) == 1 {
		updatedNs := ns.DeepCopy()
		labels := make(map[string]string)
		for k, v := range updatedNs.Labels {
			labels[k] = v
		}
		delete(labels, clusterMonitoringLabelKey)
		delete(labels, quayOperatorManagedLabelKey)
		updatedNs.Labels = labels

		patch := client.MergeFrom(&ns)
		err = r.Patch(context.Background(), updatedNs, patch)
		return err
	}

	return nil
}

func (r *QuayRegistryReconciler) cleanupGrafanaConfigMap(ctx context.Context, quay *v1.QuayRegistry) error {
	var grafanaConfigMap corev1.ConfigMap
	grafanaConfigMapName := types.NamespacedName{
		Name:      quay.GetName() + "-" + grafanaDashboardConfigMapNameSuffix,
		Namespace: grafanaDashboardConfigNamespace,
	}

	if err := r.Get(ctx, grafanaConfigMapName, &grafanaConfigMap); err == nil || !errors.IsNotFound(err) {
		return r.Delete(ctx, &grafanaConfigMap)
	}

	return nil
}

func (r *QuayRegistryReconciler) finalizeQuay(ctx context.Context, quay *v1.QuayRegistry) error {
	// NOTE: `controller-runtime` hangs rather than return "forbidden" error if insufficient RBAC permissions, so we use `WatchNamespace` to skip (https://github.com/kubernetes-sigs/controller-runtime/issues/550).
	if r.WatchNamespace != "" {
		r.Log.Info("not running in all-namespaces mode, skipping finalizer step: namespace label cleanup")
	} else {
		r.Log.Info("cleaning up namespace labels")

		if err := r.cleanupNamespaceLabels(ctx, quay); err != nil {
			return err
		}
		r.Log.Info("successfully cleaned up namespace labels")
	}

	// NOTE: `controller-runtime` hangs rather than return "forbidden" error if insufficient RBAC permissions, so we use `WatchNamespace` to skip (https://github.com/kubernetes-sigs/controller-runtime/issues/550).
	if r.WatchNamespace != "" {
		r.Log.Info("not running in all-namespaces mode, skipping finalizer step: Grafana `ConfigMap` cleanup")
	} else {
		r.Log.Info("cleaning up Grafana `ConfigMap`")
		if err := r.cleanupGrafanaConfigMap(ctx, quay); err != nil {
			return err
		}
		r.Log.Info("successfully cleaned up grafana config map")
	}

	return nil
}

// infrastructureComponents lists quay-component label values for
// infrastructure deployments that must be created before dependent
// workloads. These are never filtered out during deferral.
var infrastructureComponents = map[string]bool{
	"postgres":       true,
	"clair-postgres": true,
	"redis":          true,
}

// filterDeferredWorkloads removes dependent Deployments and Jobs from
// the given slice when deferWorkloads is true. Infrastructure
// deployments (postgres, clair-postgres, redis) are always kept.
// When deferWorkloads is false, the slice is returned unchanged.
func filterDeferredWorkloads(objects []client.Object, deferWorkloads bool) []client.Object {
	if !deferWorkloads {
		return objects
	}
	filtered := make([]client.Object, 0, len(objects))
	for _, obj := range objects {
		kind := obj.GetObjectKind().GroupVersionKind().Kind
		if kind == "Deployment" || kind == "Job" {
			component := obj.GetLabels()["quay-component"]
			if !infrastructureComponents[component] {
				continue
			}
		}
		filtered = append(filtered, obj)
	}
	return filtered
}
