package controllers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	err "errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	v1 "github.com/quay/quay-operator/apis/quay/v1"
	quaycontext "github.com/quay/quay-operator/pkg/context"
	"github.com/quay/quay-operator/pkg/kustomize"
	quaytls "github.com/quay/quay-operator/pkg/tls"
	"github.com/quay/quay/config-tool/pkg/lib/fieldgroups/hostsettings"
)

const (
	datastoreBucketNameKey = "BUCKET_NAME"
	datastoreBucketHostKey = "BUCKET_HOST"
	datastoreAccessKey     = "AWS_ACCESS_KEY_ID"
	datastoreSecretKey     = "AWS_SECRET_ACCESS_KEY"

	databaseSecretKey    = "DATABASE_SECRET_KEY"
	secretKey            = "SECRET_KEY"
	dbURI                = "DB_URI"
	dbRootPw             = "DB_ROOT_PW"
	securityScannerV4PSK = "SECURITY_SCANNER_V4_PSK"

	clairDbUser   = "CLAIR_DB_USER"
	clairDbPw     = "CLAIR_DB_PASSWORD"
	clairDbRootPw = "CLAIR_DB_ROOT_PW"
	clairDbName   = "CLAIR_DB_NAME"

	postgresTLSCA        = "POSTGRES_TLS_CA"
	postgresTLSCert      = "POSTGRES_TLS_CERT"
	postgresTLSKey       = "POSTGRES_TLS_KEY"
	clairPostgresTLSCA   = "CLAIRPOSTGRES_TLS_CA"
	clairPostgresTLSCert = "CLAIRPOSTGRES_TLS_CERT"
	clairPostgresTLSKey  = "CLAIRPOSTGRES_TLS_KEY"
)

// checkDeprecatedManagedKeys populates the provided quay context with information we
// persist between Reconcile calls. This function uses the old secret (<=3.6.4) and not
// the new one (>=3.7.0).
func (r *QuayRegistryReconciler) checkDeprecatedManagedKeys(
	ctx context.Context, qctx *quaycontext.QuayRegistryContext, quay *v1.QuayRegistry,
) error {
	listOptions := &client.ListOptions{
		Namespace: quay.GetNamespace(),
		LabelSelector: labels.SelectorFromSet(
			map[string]string{
				kustomize.QuayRegistryNameLabel: quay.GetName(),
			},
		),
	}

	var secrets corev1.SecretList
	if err := r.List(ctx, &secrets, listOptions); err != nil {
		return err
	}

	for _, secret := range secrets.Items {
		if !v1.IsManagedKeysSecretFor(quay, &secret) {
			continue
		}

		qctx.DatabaseSecretKey = string(secret.Data[databaseSecretKey])
		qctx.SecretKey = string(secret.Data[secretKey])
		qctx.DbUri = string(secret.Data[dbURI])
		qctx.DbRootPw = string(secret.Data[dbRootPw])
		qctx.SecurityScannerV4PSK = string(secret.Data[securityScannerV4PSK])
		qctx.ClairDbUser = string(secret.Data[clairDbUser])
		qctx.ClairDbPassword = string(secret.Data[clairDbPw])
		qctx.ClairDbRootPw = string(secret.Data[clairDbRootPw])
		qctx.ClairDbName = string(secret.Data[clairDbName])
		qctx.PostgresTLSCA = string(secret.Data[postgresTLSCA])
		qctx.PostgresTLSCert = string(secret.Data[postgresTLSCert])
		qctx.PostgresTLSKey = string(secret.Data[postgresTLSKey])
		qctx.ClairPostgresTLSCA = string(secret.Data[clairPostgresTLSCA])
		qctx.ClairPostgresTLSCert = string(secret.Data[clairPostgresTLSCert])
		qctx.ClairPostgresTLSKey = string(secret.Data[clairPostgresTLSKey])
		break
	}

	return nil
}

// checkManagedKeys populates the provided QuayRegistryContext with the information we
// persist in between Reconcile calls. The information kept from one Reconcile loop to
// the next is stored in a secret.
func (r *QuayRegistryReconciler) checkManagedKeys(
	ctx context.Context, qctx *quaycontext.QuayRegistryContext, quay *v1.QuayRegistry,
) error {
	nsn := types.NamespacedName{
		Name:      fmt.Sprintf("%s-%s", quay.Name, v1.ManagedKeysName),
		Namespace: quay.Namespace,
	}

	var secret corev1.Secret
	if err := r.Get(ctx, nsn, &secret); err != nil {
		if errors.IsNotFound(err) {
			return r.checkDeprecatedManagedKeys(ctx, qctx, quay)
		}
		return err
	}

	qctx.DatabaseSecretKey = string(secret.Data[databaseSecretKey])
	qctx.SecretKey = string(secret.Data[secretKey])
	qctx.DbUri = string(secret.Data[dbURI])
	qctx.DbRootPw = string(secret.Data[dbRootPw])
	qctx.SecurityScannerV4PSK = string(secret.Data[securityScannerV4PSK])
	qctx.ClairDbUser = string(secret.Data[clairDbUser])
	qctx.ClairDbPassword = string(secret.Data[clairDbPw])
	qctx.ClairDbRootPw = string(secret.Data[clairDbRootPw])
	qctx.ClairDbName = string(secret.Data[clairDbName])
	qctx.PostgresTLSCA = string(secret.Data[postgresTLSCA])
	qctx.PostgresTLSCert = string(secret.Data[postgresTLSCert])
	qctx.PostgresTLSKey = string(secret.Data[postgresTLSKey])
	qctx.ClairPostgresTLSCA = string(secret.Data[clairPostgresTLSCA])
	qctx.ClairPostgresTLSCert = string(secret.Data[clairPostgresTLSCert])
	qctx.ClairPostgresTLSKey = string(secret.Data[clairPostgresTLSKey])
	return nil
}

// checkClusterCAHash populates the provided QuayRegistryContext with revision version of the cluster provided CA configmaps.
// We must track these revisions so that we can force a restart of the QuayRegistry pods when the CA configmaps are updated.
func (r *QuayRegistryReconciler) checkClusterCAHash(
	ctx context.Context, qctx *quaycontext.QuayRegistryContext, quay *v1.QuayRegistry,
) error {
	hashConfigMapContents := func(data map[string]string, key string) string {
		certData, exists := data[key]
		if !exists {
			return ""
		}
		hash := sha256.Sum256([]byte(certData))
		hashStr := hex.EncodeToString(hash[:])
		return hashStr[len(hashStr)-8:]
	}

	// Get cluster-service-ca hash
	clusterServiceCAnsn := types.NamespacedName{
		Name:      fmt.Sprintf("%s-%s", quay.Name, v1.ClusterServiceCAName),
		Namespace: quay.Namespace,
	}
	var clusterServiceCA corev1.ConfigMap
	if err := r.Get(ctx, clusterServiceCAnsn, &clusterServiceCA); err == nil {
		qctx.ClusterServiceCAHash = hashConfigMapContents(clusterServiceCA.Data, "service-ca.crt")
		if currentHash, exists := clusterServiceCA.Annotations[v1.ClusterServiceCAName]; !exists || currentHash != qctx.ClusterServiceCAHash {
			r.Log.Info("Detected change in cluster-service-ca configmap, updating annotation to trigger restart")
			clusterServiceCA.Annotations[v1.ClusterServiceCAName] = qctx.ClusterServiceCAHash
			if err := r.Update(ctx, &clusterServiceCA); err != nil {
				r.Log.Error(err, "unable to update cluster-service-ca configmap annotations")
				return err
			}
		}
	}

	clusterTrustedCAnsn := types.NamespacedName{
		Name:      fmt.Sprintf("%s-%s", quay.Name, v1.ClusterTrustedCAName),
		Namespace: quay.Namespace,
	}
	var clusterTrustedCA corev1.ConfigMap
	if err := r.Get(ctx, clusterTrustedCAnsn, &clusterTrustedCA); err == nil {
		qctx.ClusterTrustedCAHash = hashConfigMapContents(clusterTrustedCA.Data, "ca-bundle.crt")
		if currentHash, exists := clusterTrustedCA.Annotations[v1.ClusterTrustedCAName]; !exists || currentHash != qctx.ClusterTrustedCAHash {
			r.Log.Info("Detected change in cluster-trusted-ca configmap, updating annotation to trigger restart")
			clusterTrustedCA.Annotations[v1.ClusterTrustedCAName] = qctx.ClusterTrustedCAHash
			if err := r.Update(ctx, &clusterTrustedCA); err != nil {
				r.Log.Error(err, "unable to update cluster-trusted-ca configmap annotations")
				return err
			}
		}
	}

	return nil
}

// checkManagedTLS verifies if provided bundle contains entries for ssl key and cert,
// populate the data in provided QuayRegistryContext if found.
func (r *QuayRegistryReconciler) checkManagedTLS(
	qctx *quaycontext.QuayRegistryContext, bundle *corev1.Secret,
) {
	providedTLSCert := bundle.Data["ssl.cert"]
	providedTLSKey := bundle.Data["ssl.key"]

	if len(providedTLSCert) == 0 || len(providedTLSKey) == 0 {
		r.Log.Info("TLS cert/key pair not provided, using default cluster wildcard cert")
		return
	}

	r.Log.Info("provided TLS cert/key pair in `configBundleSecret` will be used")
	qctx.TLSCert = providedTLSCert
	qctx.TLSKey = providedTLSKey
}

var errRouteProbeInProgress = fmt.Errorf("route probe in progress, awaiting ingress status")

// checkExternalTLSSecret validates and reads TLS cert/key from an external Secret referenced
// by the TLS component's secretRef. Populates TLSCert, TLSKey, and TLSSecretHash on the context.
func (r *QuayRegistryReconciler) checkExternalTLSSecret(
	ctx context.Context, qctx *quaycontext.QuayRegistryContext,
	quay *v1.QuayRegistry, bundle *corev1.Secret,
) error {
	secretRef := v1.GetTLSSecretRef(quay.Spec.Components)
	if secretRef == nil {
		return nil
	}

	if _, hasCert := bundle.Data["ssl.cert"]; hasCert {
		return fmt.Errorf(
			"tls component secretRef and ssl.cert in configBundleSecret are mutually exclusive",
		)
	}
	if _, hasKey := bundle.Data["ssl.key"]; hasKey {
		return fmt.Errorf(
			"tls component secretRef and ssl.key in configBundleSecret are mutually exclusive",
		)
	}

	secretName := secretRef.Name
	namespace := quay.GetNamespace()

	tlsCert, tlsKey, secret, err := quaytls.FetchAndValidate(ctx, r.Client, namespace, secretName)
	if err != nil {
		return err
	}

	// Auto-label the secret so the cache informer picks it up for reactive watches.
	if secret.Labels[v1.TLSSecretLabel] != "true" {
		patch := client.MergeFrom(secret.DeepCopy())
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		secret.Labels[v1.TLSSecretLabel] = "true"
		if err := r.Patch(ctx, secret, patch); err != nil {
			return fmt.Errorf("unable to label external TLS secret %q: %w", secretName, err)
		}
	}

	qctx.TLSCert = tlsCert
	qctx.TLSKey = tlsKey

	hash := sha256.Sum256(slices.Concat(tlsCert, tlsKey))
	hashStr := hex.EncodeToString(hash[:])
	qctx.TLSSecretHash = hashStr[len(hashStr)-8:]
	return nil
}

// parseServerHostname extracts the SERVER_HOSTNAME field from the config bundle
// and sets it on the QuayRegistryContext if present.
func parseServerHostname(
	qctx *quaycontext.QuayRegistryContext,
	bundle *corev1.Secret,
) error {
	var config map[string]interface{}
	if err := yaml.Unmarshal(bundle.Data["config.yaml"], &config); err != nil {
		return fmt.Errorf("unable to parse config.yaml: %w", err)
	}
	if config == nil {
		config = make(map[string]interface{})
	}

	fieldGroup, err := hostsettings.NewHostSettingsFieldGroup(config)
	if err != nil {
		return err
	}

	if fieldGroup.ServerHostname != "" {
		qctx.ServerHostname = fieldGroup.ServerHostname
	}
	return nil
}

// ensureRouteDiscovery discovers the cluster hostname and wildcard cert via a
// probe Route. Results are cached for the operator's lifetime. Returns
// errRouteProbeInProgress if the probe route exists but status.ingress is not
// yet populated (caller should requeue).
func (r *QuayRegistryReconciler) ensureRouteDiscovery(
	ctx context.Context,
	qctx *quaycontext.QuayRegistryContext,
	quay *v1.QuayRegistry,
) error {
	// Fast path: hostname already cached from a previous reconcile.
	if cached := r.clusterHostname.Load(); cached != nil {
		qctx.SupportsRoutes = true
		qctx.ClusterHostname = *cached
		if cachedCert := r.clusterWildcardCert.Load(); cachedCert != nil {
			qctx.ClusterWildcardCert = *cachedCert
		}
		return nil
	}

	routeName := fmt.Sprintf("%s-test-route", quay.GetName())
	routeNSN := types.NamespacedName{
		Name:      routeName,
		Namespace: quay.GetNamespace(),
	}

	fakeRoute := v1.EnsureOwnerReference(
		quay,
		&routev1.Route{
			ObjectMeta: metav1.ObjectMeta{
				Name:      routeName,
				Namespace: quay.GetNamespace(),
			},
			Spec: routev1.RouteSpec{
				To: routev1.RouteTargetReference{
					Kind: "Service",
					Name: "none",
				},
			},
		},
	)

	if err := r.Create(ctx, fakeRoute); err != nil && !errors.IsAlreadyExists(err) {
		r.Log.Info("failed to create probe route", "error", err)
		return nil
	}

	var rt routev1.Route
	if err := r.Get(ctx, routeNSN, &rt); err != nil {
		return fmt.Errorf("failed to get probe route: %w", err)
	}

	if len(rt.Status.Ingress) == 0 {
		r.Log.Info("waiting to detect routerCanonicalHostname")
		return errRouteProbeInProgress
	}

	// Extract and cache cluster hostname.
	prefix := fmt.Sprintf("router-%s.", rt.Status.Ingress[0].RouterName)
	cnname := rt.Status.Ingress[0].RouterCanonicalHostname
	hostname := strings.TrimPrefix(cnname, prefix)
	r.Log.Info("detected cluster hostname", "hostname", hostname)

	qctx.SupportsRoutes = true
	qctx.ClusterHostname = hostname
	r.clusterHostname.Store(&hostname)

	// Best-effort wildcard cert extraction.
	wildcard, err := getCertificatesPEM(rt.Spec.Host + ":443")
	if err != nil {
		r.Log.Info("failed to extract wildcard cert, continuing without it", "error", err)
	} else {
		qctx.ClusterWildcardCert = wildcard
		r.clusterWildcardCert.Store(&wildcard)
	}

	if err := r.Delete(ctx, &rt); err != nil && !errors.IsNotFound(err) {
		r.Log.Error(err, "failed to delete probe route")
	}

	return nil
}

// fillServerHostname derives ServerHostname from ClusterHostname if not
// explicitly set in the config bundle.
func fillServerHostname(
	qctx *quaycontext.QuayRegistryContext,
	quay *v1.QuayRegistry,
) {
	if qctx.ServerHostname != "" {
		return
	}
	if qctx.ClusterHostname == "" {
		return
	}
	qctx.ServerHostname = fmt.Sprintf(
		"%s-quay-%s.%s",
		quay.GetName(),
		quay.GetNamespace(),
		qctx.ClusterHostname,
	)
}

func (r *QuayRegistryReconciler) checkObjectBucketClaimsAvailable(
	ctx context.Context, qctx *quaycontext.QuayRegistryContext, quay *v1.QuayRegistry,
) error {
	dstorensn := types.NamespacedName{
		Name:      fmt.Sprintf("%s-quay-datastore", quay.GetName()),
		Namespace: quay.GetNamespace(),
	}

	var claims unstructured.UnstructuredList
	claims.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "objectbucket.io",
		Version: "v1alpha1",
		Kind:    "ObjectBucketClaimList",
	})
	if err := r.List(ctx, &claims, client.InNamespace(quay.GetNamespace())); err != nil {
		return fmt.Errorf("unable to list object bucket claims: %s", err)
	}

	qctx.SupportsObjectStorage = true
	r.Log.Info("cluster supports `ObjectBucketClaims` API")

	for _, obc := range claims.Items {
		if obc.GetNamespace()+"/"+obc.GetName() != dstorensn.String() {
			continue
		}

		r.Log.Info("`ObjectBucketClaim` exists")

		var datastoreSecret corev1.Secret
		if err := r.Get(ctx, dstorensn, &datastoreSecret); err != nil {
			r.Log.Error(err, "error retrieving secret, bucket claim not ready")
			return fmt.Errorf("awaiting for bucket claim to be processed")
		}

		var datastoreConfig corev1.ConfigMap
		if err := r.Get(ctx, dstorensn, &datastoreConfig); err != nil {
			r.Log.Error(err, "error retrieving config map, bucket claim not ready")
			return fmt.Errorf("awaiting for bucket claim to be processed")
		}

		r.Log.Info("found `ObjectBucketClaim` and credentials `Secret`, `ConfigMap`")
		host := string(datastoreConfig.Data[datastoreBucketHostKey])
		if strings.Contains(host, ".svc") {
			if !strings.Contains(host, ".svc.cluster.local") {
				host = strings.ReplaceAll(host, ".svc", ".svc.cluster.local")
			}
		}

		qctx.StorageBucketName = string(datastoreConfig.Data[datastoreBucketNameKey])
		qctx.StorageHostname = host
		qctx.StorageAccessKey = string(datastoreSecret.Data[datastoreAccessKey])
		qctx.StorageSecretKey = string(datastoreSecret.Data[datastoreSecretKey])
		qctx.ObjectStorageInitialized = true
		return nil
	}

	r.Log.Info("`ObjectBucketClaim` not found")
	return nil
}

// checkManagedDatabaseReady checks whether managed database deployments are
// ready to accept connections. When a database component is unmanaged we
// cannot verify its readiness, so we optimistically mark it as initialized.
// When managed, the deployment must request replicas and have at least one
// ready replica. AvailableReplicas is not sufficient: during an upgrade the
// status can still report available replicas after the deployment has been
// scaled to zero, and the Alembic migration job must not start against it.
func (r *QuayRegistryReconciler) checkManagedDatabaseReady(
	ctx context.Context, qctx *quaycontext.QuayRegistryContext, quay *v1.QuayRegistry,
) {
	log := r.Log.WithValues("QuayRegistry", quay.GetName())

	checkDeployment := func(component v1.ComponentKind, suffix string) bool {
		if !v1.ComponentIsManaged(quay.Spec.Components, component) {
			log.Info("database component unmanaged, marking initialized",
				"component", component, "deployment", suffix)
			return true
		}
		name := fmt.Sprintf("%s-%s", quay.GetName(), suffix)
		var dep appsv1.Deployment
		if err := r.Get(ctx, types.NamespacedName{
			Name:      name,
			Namespace: quay.GetNamespace(),
		}, &dep); err != nil {
			log.Info("database deployment not found, not initialized",
				"component", component, "deployment", name)
			return false
		}
		desired := int32(1)
		if dep.Spec.Replicas != nil {
			desired = *dep.Spec.Replicas
		}
		ready := desired > 0 && dep.Status.ReadyReplicas > 0
		log.Info("database deployment status",
			"component", component,
			"deployment", name,
			"desiredReplicas", desired,
			"availableReplicas", dep.Status.AvailableReplicas,
			"readyReplicas", dep.Status.ReadyReplicas,
			"replicas", dep.Status.Replicas,
			"initialized", ready,
		)
		return ready
	}

	qctx.DatabaseInitialized = checkDeployment(v1.ComponentPostgres, "quay-database")
	qctx.ClairDatabaseInitialized = checkDeployment(v1.ComponentClairPostgres, "clair-postgres")
}

// checkBuildManagerAvailable verifies if the config bundle contains an entry pointing to the
// buildman host. If it contains then sets it properly in the provided QuayRegistryContext
func (r *QuayRegistryReconciler) checkBuildManagerAvailable(
	qctx *quaycontext.QuayRegistryContext, bundle *corev1.Secret,
) error {
	var config map[string]interface{}
	if err := yaml.Unmarshal(bundle.Data["config.yaml"], &config); err != nil {
		return err
	}

	if buildManagerHostname, ok := config["BUILDMAN_HOSTNAME"]; ok {
		qctx.BuildManagerHostname = buildManagerHostname.(string)
	}

	return nil
}

// Validates if the monitoring component can be run. We assume that we are
// running in an Openshift environment with cluster monitoring enabled for our
// monitoring component to work
func (r *QuayRegistryReconciler) checkMonitoringAvailable(
	ctx context.Context, qctx *quaycontext.QuayRegistryContext,
) error {
	if len(r.WatchNamespace) > 0 {
		msg := "monitoring is only supported in AllNamespaces mode"
		r.Log.Info(msg)
		return err.New(msg)
	}

	var serviceMonitors unstructured.UnstructuredList
	serviceMonitors.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "monitoring.coreos.com",
		Version: "v1",
		Kind:    "ServiceMonitorList",
	})
	if err := r.List(ctx, &serviceMonitors); err != nil {
		r.Log.Info("Unable to find ServiceMonitor CRD. Monitoring component disabled")
		return err
	}
	r.Log.Info("cluster supports `ServiceMonitor` API")

	var prometheusRules unstructured.UnstructuredList
	prometheusRules.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "monitoring.coreos.com",
		Version: "v1",
		Kind:    "PrometheusRuleList",
	})
	if err := r.List(ctx, &prometheusRules); err != nil {
		r.Log.Info("Unable to find PrometheusRule CRD. Monitoring component disabled")
		return err
	}
	r.Log.Info("cluster supports `PrometheusRules` API")

	namespaceKey := types.NamespacedName{
		Name: grafanaDashboardConfigNamespace,
	}

	var grafanaDashboardNamespace corev1.Namespace
	if err := r.Get(ctx, namespaceKey, &grafanaDashboardNamespace); err != nil {
		return fmt.Errorf("unable to get grafana namespace: %s", err)
	}

	r.Log.Info(grafanaDashboardConfigNamespace + " found")
	qctx.SupportsMonitoring = true
	return nil
}

// checkPostgresVersion returns the image name used by the currently deployed postgres version
func (r *QuayRegistryReconciler) checkNeedsPostgresUpgradeForComponent(
	ctx context.Context, qctx *quaycontext.QuayRegistryContext, quay *v1.QuayRegistry, component v1.ComponentKind,
) (err error, scaledDown bool) {
	componentInfo := map[v1.ComponentKind]struct {
		deploymentSuffix string
		upgradeField     *bool
	}{
		v1.ComponentClairPostgres: {"clair-postgres", &qctx.NeedsClairPgUpgrade},
		v1.ComponentPostgres:      {"quay-database", &qctx.NeedsPgUpgrade},
	}

	info, ok := componentInfo[component]
	if !ok {
		return fmt.Errorf("invalid component kind: %s", component), false
	}

	deploymentName := fmt.Sprintf("%s-%s", quay.GetName(), info.deploymentSuffix)
	r.Log.Info(fmt.Sprintf("getting %s version", component))

	postgresDeployment := &appsv1.Deployment{}
	if err := r.Get(
		ctx,
		types.NamespacedName{
			Name:      deploymentName,
			Namespace: quay.GetNamespace(),
		},
		postgresDeployment,
	); err != nil {
		r.Log.Info(fmt.Sprintf("%s deployment not found, skipping", component))
		return nil, true
	}

	deployedImageName := postgresDeployment.Spec.Template.Spec.Containers[0].Image
	r.Log.Info(fmt.Sprintf("%s deployment found", component), "image", deployedImageName)

	expectedImage, err := kustomize.ComponentImageFor(component)
	if err != nil {
		r.Log.Error(err, "failed to get postgres image")
	}

	expectedName := expectedImage.NewName
	if expectedName == "" {
		expectedName = expectedImage.Name
	}

	currentName := extractImageName(deployedImageName)

	// Extract repository names by finding the last component after splitting by '/'
	// This handles cases where repository names contain slashes (e.g., "quay.io/org/repo")
	currentRepoName := currentName[strings.LastIndex(currentName, "/")+1:]
	expectedRepoName := expectedName[strings.LastIndex(expectedName, "/")+1:]

	if currentRepoName != expectedRepoName {
		r.Log.Info(fmt.Sprintf("%s needs to perform an upgrade, marking in context", component))
		*info.upgradeField = true
	} else {
		r.Log.Info(fmt.Sprintf("%s does not need to perform an upgrade", component))
		return nil, true
	}

	// at this point we have determined that these postgres deployments need to be upgraded and can set them to 0 replicas
	// so that the upgrade job can run with no interference
	r.Log.Info(fmt.Sprintf("scaling down %s deployment", component))
	postgresDeployment.Spec.Replicas = &[]int32{0}[0]
	postgresDeployment.Spec.Template.Spec.TerminationGracePeriodSeconds = &[]int64{600}[0]
	if err := r.Update(ctx, postgresDeployment); err != nil {
		r.Log.Error(err, "unable to update postgres deployment replicas")
	}
	// now we wait to ensure that the deployment has scaled down before we proceed

	terminatingPods := []corev1.Pod{}
	podList := &corev1.PodList{}
	labelSelector, err := metav1.LabelSelectorAsSelector(postgresDeployment.Spec.Selector)
	if err != nil {
		r.Log.Error(err, "unable to get label selector for postgres deployment")
	}
	err = r.List(ctx, podList, &client.ListOptions{
		LabelSelector: labelSelector,
	})
	if err != nil {
		r.Log.Error(err, "unable to list pods for postgres deployment")
		return err, false
	}

	for _, pod := range podList.Items {
		if pod.Status.Phase == corev1.PodRunning {
			terminatingPods = append(terminatingPods, pod)
		}
	}

	if len(terminatingPods) > 0 {
		r.Log.Info(fmt.Sprintf("Found %d pods in terminating status", len(terminatingPods)))
		return nil, false
	}

	return nil, true
}

func extractImageName(imageName string) string {
	parts := strings.Split(imageName, "@")
	if len(parts) > 1 {
		return parts[0]
	}
	parts = strings.Split(imageName, ":")
	if len(parts) > 1 {
		return parts[0]
	}
	return imageName
}

// Taken from https://stackoverflow.com/questions/46735347/how-can-i-fetch-a-certificate-from-a-url
func getCertificatesPEM(address string) ([]byte, error) {
	conn, err := tls.Dial("tcp", address, &tls.Config{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	var b bytes.Buffer
	for _, cert := range conn.ConnectionState().PeerCertificates {
		err := pem.Encode(&b, &pem.Block{
			Type:  "CERTIFICATE",
			Bytes: cert.Raw,
		})
		if err != nil {
			return nil, err
		}
	}

	return b.Bytes(), nil
}

const (
	quayPostgresSSLRootCert    = "/run/secrets/postgresql/ca.crt"
	quayPostgresServiceCARoot  = "/conf/stack/extra_ca_certs/service-ca.crt"
	clairPostgresSSLRootCert   = "/clair-db-tls/ca.crt"
	clairPostgresServiceCARoot = "/var/run/certs/service-ca.crt"
	serviceCAAnnotationKey     = "service.beta.openshift.io/serving-cert-secret-name"
)

func resolvePostgresTLSSource(qctx *quaycontext.QuayRegistryContext, quay *v1.QuayRegistry) {
	type check struct {
		kind           v1.ComponentKind
		setUseCA       func(bool)
		setSSLRoot     func(string)
		selfSignedRoot string
		serviceCARoot  string
	}

	checks := []check{
		{
			kind:           v1.ComponentPostgres,
			setUseCA:       func(b bool) { qctx.PostgresUseServiceCA = b },
			setSSLRoot:     func(s string) { qctx.PostgresSSLRootCert = s },
			selfSignedRoot: quayPostgresSSLRootCert,
			serviceCARoot:  quayPostgresServiceCARoot,
		},
		{
			kind:           v1.ComponentClairPostgres,
			setUseCA:       func(b bool) { qctx.ClairPostgresUseServiceCA = b },
			setSSLRoot:     func(s string) { qctx.ClairPostgresSSLRootCert = s },
			selfSignedRoot: clairPostgresSSLRootCert,
			serviceCARoot:  clairPostgresServiceCARoot,
		},
	}

	for _, c := range checks {
		override := v1.GetTLSOverrideForComponent(quay, c.kind)
		if override == nil || !override.Enabled {
			c.setUseCA(false)
			c.setSSLRoot("")
			continue
		}

		if override.SecretRef == nil && qctx.SupportsRoutes {
			c.setUseCA(true)
			c.setSSLRoot(c.serviceCARoot)
		} else {
			c.setUseCA(false)
			c.setSSLRoot(c.selfSignedRoot)
		}
	}
}

func postgresServiceName(quay *v1.QuayRegistry, kind v1.ComponentKind) string {
	switch kind {
	case v1.ComponentPostgres:
		return quay.GetName() + "-quay-database"
	case v1.ComponentClairPostgres:
		return quay.GetName() + "-clair-postgres"
	default:
		return quay.GetName() + "-quay-database"
	}
}

func postgresTLSSecretNameForServiceCA(quay *v1.QuayRegistry, kind v1.ComponentKind) string {
	prefix := quay.GetName() + "-"
	switch kind {
	case v1.ComponentPostgres:
		return prefix + "postgres-tls"
	case v1.ComponentClairPostgres:
		return prefix + "clairpostgres-tls"
	default:
		return prefix + "postgres-tls"
	}
}

func useServiceCAForComponent(qctx *quaycontext.QuayRegistryContext, kind v1.ComponentKind) bool {
	switch kind {
	case v1.ComponentPostgres:
		return qctx.PostgresUseServiceCA
	case v1.ComponentClairPostgres:
		return qctx.ClairPostgresUseServiceCA
	default:
		return false
	}
}

func (r *QuayRegistryReconciler) ensurePostgresServiceCAAnnotation(
	ctx context.Context,
	qctx *quaycontext.QuayRegistryContext,
	quay *v1.QuayRegistry,
	kind v1.ComponentKind,
) error {
	svcName := postgresServiceName(quay, kind)
	nsn := types.NamespacedName{Name: svcName, Namespace: quay.Namespace}

	var svc corev1.Service
	if e := r.Get(ctx, nsn, &svc); e != nil {
		if errors.IsNotFound(e) {
			return nil
		}
		return fmt.Errorf("unable to get postgres service %q: %w", svcName, e)
	}

	useServiceCA := useServiceCAForComponent(qctx, kind)
	secretName := postgresTLSSecretNameForServiceCA(quay, kind)
	currentAnnotation := ""
	if svc.Annotations != nil {
		currentAnnotation = svc.Annotations[serviceCAAnnotationKey]
	}

	if useServiceCA {
		if currentAnnotation != secretName {
			if svc.Annotations == nil {
				svc.Annotations = map[string]string{}
			}
			svc.Annotations[serviceCAAnnotationKey] = secretName
			if e := r.Update(ctx, &svc); e != nil {
				return fmt.Errorf("unable to annotate postgres service %q: %w", svcName, e)
			}
			r.Log.Info("annotated postgres service for service CA", "service", svcName, "secret", secretName)
		}

		var servingSecret corev1.Secret
		secretNSN := types.NamespacedName{Name: secretName, Namespace: quay.Namespace}
		if e := r.Get(ctx, secretNSN, &servingSecret); e != nil {
			if errors.IsNotFound(e) {
				return fmt.Errorf(
					"serving certificate secret %q for %s not yet created by service CA operator — will retry",
					secretName, kind,
				)
			}
			return fmt.Errorf("unable to check serving cert secret %q: %w", secretName, e)
		}
	} else {
		if currentAnnotation != "" {
			delete(svc.Annotations, serviceCAAnnotationKey)
			if e := r.Update(ctx, &svc); e != nil {
				return fmt.Errorf("unable to remove service CA annotation from %q: %w", svcName, e)
			}
			r.Log.Info("removed service CA annotation from postgres service", "service", svcName)
		}
	}

	return nil
}

// checkPostgresTLSSecrets validates user-provided TLS Secrets referenced by
// secretRef on postgres and clairpostgres components. When valid, the cert
// data is populated into the context for use by Inflate.
func (r *QuayRegistryReconciler) checkPostgresTLSSecrets(
	ctx context.Context, qctx *quaycontext.QuayRegistryContext, quay *v1.QuayRegistry,
) error {
	checks := []struct {
		kind   v1.ComponentKind
		setCA  func(string)
		setCrt func(string)
		setKey func(string)
	}{
		{
			kind:   v1.ComponentPostgres,
			setCA:  func(s string) { qctx.PostgresTLSCA = s },
			setCrt: func(s string) { qctx.PostgresTLSCert = s },
			setKey: func(s string) { qctx.PostgresTLSKey = s },
		},
		{
			kind:   v1.ComponentClairPostgres,
			setCA:  func(s string) { qctx.ClairPostgresTLSCA = s },
			setCrt: func(s string) { qctx.ClairPostgresTLSCert = s },
			setKey: func(s string) { qctx.ClairPostgresTLSKey = s },
		},
	}

	for _, c := range checks {
		override := v1.GetTLSOverrideForComponent(quay, c.kind)
		if override == nil || !override.Enabled || override.SecretRef == nil {
			continue
		}

		name := override.SecretRef.Name
		nsn := types.NamespacedName{Name: name, Namespace: quay.Namespace}

		var secret corev1.Secret
		if e := r.Get(ctx, nsn, &secret); e != nil {
			if errors.IsNotFound(e) {
				return fmt.Errorf("%s TLS secret %q not found", c.kind, name)
			}
			return fmt.Errorf("unable to get %s TLS secret %q: %w", c.kind, name, e)
		}

		ca, caOK := secret.Data["ca.crt"]
		crt, crtOK := secret.Data["tls.crt"]
		key, keyOK := secret.Data["tls.key"]

		if !caOK || len(ca) == 0 {
			return fmt.Errorf("%s TLS secret %q missing required key \"ca.crt\"", c.kind, name)
		}
		if !crtOK || len(crt) == 0 {
			return fmt.Errorf("%s TLS secret %q missing required key \"tls.crt\"", c.kind, name)
		}
		if !keyOK || len(key) == 0 {
			return fmt.Errorf("%s TLS secret %q missing required key \"tls.key\"", c.kind, name)
		}

		if _, e := tls.X509KeyPair(crt, key); e != nil {
			return fmt.Errorf("%s TLS certificate and private key in secret %q do not match: %w", c.kind, name, e)
		}

		caBlock, _ := pem.Decode(ca)
		if caBlock == nil {
			return fmt.Errorf("%s TLS secret %q: ca.crt is not valid PEM", c.kind, name)
		}
		if _, e := x509.ParseCertificate(caBlock.Bytes); e != nil {
			return fmt.Errorf("%s TLS secret %q: failed to parse ca.crt: %w", c.kind, name, e)
		}

		block, _ := pem.Decode(crt)
		if block == nil {
			return fmt.Errorf("%s TLS secret %q: tls.crt is not valid PEM", c.kind, name)
		}
		cert, e := x509.ParseCertificate(block.Bytes)
		if e != nil {
			return fmt.Errorf("%s TLS secret %q: failed to parse tls.crt: %w", c.kind, name, e)
		}
		if cert.NotAfter.Before(time.Now()) {
			return fmt.Errorf("%s TLS certificate in secret %q expired on %s", c.kind, name, cert.NotAfter.Format(time.RFC3339))
		}

		c.setCA(string(ca))
		c.setCrt(string(crt))
		c.setKey(string(key))
	}

	return nil
}

var (
	errSTSConflictingCredentials = fmt.Errorf(
		"ROLEARN is set but configBundleSecret contains static AWS credentials " +
			"(s3_access_key/s3_secret_key in DISTRIBUTED_STORAGE_CONFIG). " +
			"Remove static credentials from your storage config to enable STS authentication",
	)
	errSTSCRDNotAvailable = fmt.Errorf(
		"ROLEARN is set but CredentialsRequest CRD is not available. " +
			"STS authentication requires OpenShift 4.14+ with Cloud Credential Operator",
	)
)

// checkSTSCapability detects whether the operator is configured for AWS STS
// authentication via the ROLEARN env var. STS is enabled only for unmanaged
// S3Storage on an AWS cluster using CCO's timed-token configuration.
func (r *QuayRegistryReconciler) checkSTSCapability(
	ctx context.Context,
	qctx *quaycontext.QuayRegistryContext,
	quay *v1.QuayRegistry,
	usercfg map[string]interface{},
) error {
	roleARN := strings.TrimSpace(os.Getenv("ROLEARN"))
	if roleARN == "" {
		return nil
	}

	if v1.ComponentIsManaged(quay.Spec.Components, v1.ComponentObjectStorage) {
		r.Log.Info("ROLEARN is set but objectstorage is managed; STS only applies to unmanaged objectstorage pointing at AWS S3")
		return nil
	}

	buckets, staticCredentials, err := s3StorageConfiguration(usercfg)
	if err != nil {
		return err
	}
	if len(buckets) == 0 {
		r.Log.Info("ROLEARN is set but no unmanaged S3Storage backend is configured; skipping STS")
		return nil
	}
	if staticCredentials {
		return errSTSConflictingCredentials
	}

	if !r.supportsCredentialsRequest {
		return errSTSCRDNotAvailable
	}
	if err := r.checkAWSTimedTokenCluster(ctx); err != nil {
		return err
	}

	qctx.StorageSTSEnabled = true
	qctx.STSRoleARN = roleARN
	qctx.STSStorageBuckets = buckets
	r.Log.Info("STS authentication enabled", "roleARN", roleARN, "buckets", buckets)
	return nil
}

// checkAWSTimedTokenCluster mirrors the capability checks used by CCO for
// short-lived tokens and additionally restricts this AWS-specific flow to AWS.
func (r *QuayRegistryReconciler) checkAWSTimedTokenCluster(ctx context.Context) error {
	var infrastructure configv1.Infrastructure
	if err := r.Get(ctx, types.NamespacedName{Name: "cluster"}, &infrastructure); err != nil {
		return fmt.Errorf("unable to determine infrastructure platform for STS: %w", err)
	}

	var platform configv1.PlatformType
	if infrastructure.Status.PlatformStatus != nil {
		platform = infrastructure.Status.PlatformStatus.Type
	}
	if platform != configv1.AWSPlatformType {
		return fmt.Errorf("ROLEARN is set but the cluster platform is %q; AWS STS requires an AWS cluster", platform)
	}

	cloudCredential := &unstructured.Unstructured{}
	cloudCredential.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "operator.openshift.io", Version: "v1", Kind: "CloudCredential",
	})
	if err := r.Get(ctx, types.NamespacedName{Name: "cluster"}, cloudCredential); err != nil {
		return fmt.Errorf("unable to determine Cloud Credential Operator mode for STS: %w", err)
	}
	mode, _, err := unstructured.NestedString(cloudCredential.Object, "spec", "credentialsMode")
	if err != nil {
		return fmt.Errorf("unable to read Cloud Credential Operator mode for STS: %w", err)
	}
	if mode != "Manual" {
		return fmt.Errorf("ROLEARN is set but Cloud Credential Operator mode is %q; AWS STS requires Manual mode", mode)
	}

	var authentication configv1.Authentication
	if err := r.Get(ctx, types.NamespacedName{Name: "cluster"}, &authentication); err != nil {
		return fmt.Errorf("unable to determine service account issuer for STS: %w", err)
	}
	if strings.TrimSpace(authentication.Spec.ServiceAccountIssuer) == "" {
		return fmt.Errorf("ROLEARN is set but the cluster service account issuer is empty; AWS STS requires a configured OIDC issuer")
	}

	return nil
}

// s3StorageConfiguration returns the buckets used by S3Storage entries and
// whether any of those entries contain static AWS credentials. Other storage
// drivers, including the legacy STSS3Storage driver, are intentionally ignored.
func s3StorageConfiguration(usercfg map[string]interface{}) ([]string, bool, error) {
	dsc, ok := usercfg["DISTRIBUTED_STORAGE_CONFIG"]
	if !ok {
		return nil, false, nil
	}

	storageMap, ok := dsc.(map[string]interface{})
	if !ok {
		return nil, false, fmt.Errorf("DISTRIBUTED_STORAGE_CONFIG must be a map")
	}

	bucketSet := map[string]struct{}{}
	staticCredentials := false
	for location, entry := range storageMap {
		entryList, ok := entry.([]interface{})
		if !ok || len(entryList) < 2 {
			continue
		}
		storageType, ok := entryList[0].(string)
		if !ok || storageType != "S3Storage" {
			continue
		}
		args, ok := entryList[1].(map[string]interface{})
		if !ok {
			return nil, false, fmt.Errorf("S3Storage location %q must contain a configuration map", location)
		}
		bucket, ok := args["s3_bucket"].(string)
		bucket = strings.TrimSpace(bucket)
		if !ok || bucket == "" {
			return nil, false, fmt.Errorf("S3Storage location %q is missing s3_bucket", location)
		}
		bucketSet[bucket] = struct{}{}
		for _, key := range []string{"s3_access_key", "s3_secret_key"} {
			if value, ok := args[key].(string); ok && strings.TrimSpace(value) != "" {
				staticCredentials = true
			}
		}
	}

	buckets := make([]string, 0, len(bucketSet))
	for bucket := range bucketSet {
		buckets = append(buckets, bucket)
	}
	slices.Sort(buckets)
	return buckets, staticCredentials, nil
}

func hasStaticAWSStorageKeys(usercfg map[string]interface{}) bool {
	_, hasStatic, _ := s3StorageConfiguration(usercfg)
	return hasStatic
}
