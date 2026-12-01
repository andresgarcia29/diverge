package routing

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/multicluster"
)

// GatewayRouter implements Router using Gateway API HTTPRoute resources.
// It creates HTTPRoute resources with header-based routing to direct
// traffic to preview environment services, mirroring the GRPCRouter
// pattern for HTTP traffic.
type GatewayRouter struct {
	Client         client.Client
	Namespace      string
	ClusterClients multicluster.Resolver
	scopedRemote   bool
}

func (r *GatewayRouter) routerForEnv(ctx context.Context, env *v1alpha1.Environment) (*GatewayRouter, error) {
	if r.scopedRemote {
		return r, nil
	}
	if pinned, ok := multicluster.TargetFromContext(ctx); ok && pinned != nil {
		if !pinned.IsRemote {
			return r, nil
		}
		return &GatewayRouter{
			Client:       pinned.Client,
			Namespace:    r.Namespace,
			scopedRemote: true,
		}, nil
	}
	if !multicluster.IsRemoteEnv(env) {
		return r, nil
	}
	resolver := r.ClusterClients
	if resolver == nil && r.Client != nil {
		resolver = multicluster.NewManager(r.Client, nil, nil, r.Client.Scheme())
	}
	if resolver == nil {
		return nil, fmt.Errorf("multi-cluster resolver is not configured")
	}
	target, err := resolver.Resolve(ctx, env)
	if err != nil {
		return nil, err
	}
	return &GatewayRouter{
		Client:       target.Client,
		Namespace:    r.Namespace,
		scopedRemote: true,
	}, nil
}

var _ Router = (*GatewayRouter)(nil)

// ErrHostnameTooLong is returned when a derived subdomain hostname exceeds the
// DNS maximum of 253 characters.
var ErrHostnameTooLong = errors.New("derived hostname exceeds 253 characters")

const (
	AnnotationParentKind          = "divergedev.com/parent-kind"
	AnnotationExternalDNS         = "divergedev.com/external-dns"
	AnnotationExternalDNSHostname = "divergedev.com/external-dns-hostname"
	AnnotationClusterIssuer       = "divergedev.com/cluster-issuer"
	AnnotationIssuer              = "divergedev.com/issuer"

	// LabelPreviewGroup marks an Environment the PreviewGroup controller
	// created for one member service of a group.
	LabelPreviewGroup = "divergedev.com/previewgroup"
)

var managedRouteAnnotationKeys = []string{
	"external-dns.alpha.kubernetes.io/hostname",
	"external-dns.alpha.kubernetes.io/ttl",
	"cert-manager.io/cluster-issuer",
	"cert-manager.io/issuer",
}

// Reconcile creates or updates routing resources for each changed service
// in the environment, configuring header-based routing rules.
// Supports both HTTPRoute (default) and GRPCRoute (when protocol=grpc).
// Also creates GAMMA mesh routes (parentRef=Service) for east-west traffic.
func (r *GatewayRouter) Reconcile(ctx context.Context, env *v1alpha1.Environment) error {
	scoped, err := r.routerForEnv(ctx, env)
	if err != nil {
		return fmt.Errorf("failed to resolve target cluster for gateway routing: %w", err)
	}
	if scoped != r {
		return scoped.Reconcile(ctx, env)
	}

	logger := log.FromContext(ctx).WithName("gateway-router")

	headerKey := env.Spec.Routing.HeaderKey
	if headerKey == "" {
		headerKey = "x-diverge-env"
	}

	headerValue := env.Spec.Routing.HeaderValue
	if headerValue == "" {
		headerValue = env.Name
	}

	parentRefName := "diverge-gateway"
	backendPort := int64(8080)
	protocol := "http"
	if cfg := env.Spec.ServiceConfig; cfg != nil {
		if cfg.ParentRef != "" {
			parentRefName = cfg.ParentRef
		}
		if cfg.Port > 0 {
			backendPort = int64(cfg.Port)
		}
		if cfg.HeaderKey != "" {
			headerKey = cfg.HeaderKey
		}
		if cfg.Protocol != "" {
			protocol = cfg.Protocol
		}
	}

	ns := r.namespace(env)
	services := effectiveChangedServices(env)

	for _, svc := range services {
		routeName := fmt.Sprintf("%s-%s", env.Name, svc)

		if protocol == "grpc" {
			if err := r.reconcileGRPCRoute(ctx, env, routeName, svc, ns, parentRefName, headerKey, headerValue, backendPort); err != nil {
				return err
			}
		} else {
			if err := r.reconcileHTTPRoute(ctx, env, routeName, svc, ns, parentRefName, headerKey, headerValue, backendPort); err != nil {
				return err
			}
		}

		// GAMMA mesh route: parentRef is the baseline Service for east-west routing
		if cfg := env.Spec.ServiceConfig; cfg != nil && cfg.ServiceName != "" {
			meshRouteName := fmt.Sprintf("%s-%s-mesh", env.Name, svc)
			meshParentRef := "Service/" + cfg.ServiceName
			if protocol == "grpc" {
				if err := r.reconcileGRPCRoute(ctx, env, meshRouteName, svc, ns, meshParentRef, headerKey, headerValue, backendPort); err != nil {
					return err
				}
			} else {
				if err := r.reconcileHTTPRoute(ctx, env, meshRouteName, svc, ns, meshParentRef, headerKey, headerValue, backendPort); err != nil {
					return err
				}
			}
		}
	}

	logger.Info("Reconciled routes",
		"environment", env.Name,
		"services", len(services),
		"protocol", protocol,
	)
	return nil
}

// reconcileRoute creates or updates a single route (HTTPRoute or GRPCRoute).
func (r *GatewayRouter) reconcileRoute(ctx context.Context, env *v1alpha1.Environment, kind, apiVersion, routeName, svc, ns, parentRefName, headerKey, headerValue string, backendPort int64) error {
	logger := log.FromContext(ctx).WithName("gateway-router")

	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetName(routeName)
	u.SetNamespace(ns)
	u.SetLabels(map[string]string{
		"divergedev.com/environment": env.Name,
		"divergedev.com/managed-by":  "diverge",
	})

	var hostnames []interface{}
	var matches []interface{}

	if env.Spec.Routing.Mode == "subdomain" && env.Spec.Routing.BaseDomain != "" {
		// Subdomain mode: route by hostname, no header match needed
		hostname := fmt.Sprintf("%s.%s", env.Name, env.Spec.Routing.BaseDomain)
		if len(hostname) > 253 {
			return fmt.Errorf("%w: %q (%d chars)", ErrHostnameTooLong, hostname, len(hostname))
		}
		hostnames = append(hostnames, hostname)
		// No header matches - all traffic to this hostname goes to preview
		matchRule := map[string]interface{}{}
		if kind == "HTTPRoute" {
			if cfg := env.Spec.ServiceConfig; cfg != nil && cfg.PathPrefix != "" {
				matchRule["path"] = map[string]interface{}{
					"type":  "PathPrefix",
					"value": cfg.PathPrefix,
				}
			}
		}
		matches = []interface{}{matchRule}
	} else {
		// Header mode (default): match on header
		matchRule := map[string]interface{}{
			"headers": []interface{}{
				map[string]interface{}{
					"type":  "Exact",
					"name":  headerKey,
					"value": headerValue,
				},
			},
		}
		if kind == "HTTPRoute" {
			if cfg := env.Spec.ServiceConfig; cfg != nil && cfg.PathPrefix != "" {
				matchRule["path"] = map[string]interface{}{
					"type":  "PathPrefix",
					"value": cfg.PathPrefix,
				}
			}
		}
		matches = []interface{}{matchRule}

		if env.Spec.Routing.Cookie != nil && env.Spec.Routing.Cookie.Enabled && kind == "HTTPRoute" {
			cookieMatch := map[string]interface{}{
				"headers": []interface{}{
					map[string]interface{}{
						"type":  "RegularExpression",
						"name":  "Cookie",
						"value": fmt.Sprintf(`(?:^|;\s*)%s=%s(?:;|$)`, regexp.QuoteMeta(headerKey), regexp.QuoteMeta(headerValue)),
					},
				},
			}
			if kind == "HTTPRoute" {
				if cfg := env.Spec.ServiceConfig; cfg != nil && cfg.PathPrefix != "" {
					cookieMatch["path"] = map[string]interface{}{
						"type":  "PathPrefix",
						"value": cfg.PathPrefix,
					}
				}
			}
			matches = append(matches, cookieMatch)
		}
	}

	existing := &unstructured.Unstructured{}
	existing.SetAPIVersion(apiVersion)
	existing.SetKind(kind)
	existingErr := r.Client.Get(ctx, client.ObjectKey{Name: routeName, Namespace: ns}, existing)
	if existingErr != nil && client.IgnoreNotFound(existingErr) != nil {
		return fmt.Errorf("failed to get %s for %s: %w", kind, svc, existingErr)
	}
	existingFound := existingErr == nil
	var existingForResolve *unstructured.Unstructured
	if existingFound {
		existingForResolve = existing
	}

	resolvedParentName, isServiceParent, err := r.resolveParentRef(ctx, env, ns, parentRefName, existingForResolve)
	if err != nil {
		return err
	}
	if !isServiceParent {
		if customHost := resolveCustomExternalDNSHostname(env); customHost != "" {
			if len(customHost) > 253 {
				return fmt.Errorf("%w: %q (%d chars)", ErrHostnameTooLong, customHost, len(customHost))
			}
			alreadyPresent := false
			for _, h := range hostnames {
				if fmt.Sprint(h) == customHost {
					alreadyPresent = true
					break
				}
			}
			if !alreadyPresent {
				hostnames = append(hostnames, customHost)
			}
		}
	}

	selectedGatewayNS := ns
	parentRef := map[string]interface{}{
		"name": resolvedParentName,
	}
	if isServiceParent {
		parentRef["kind"] = "Service"
		parentRef["group"] = ""
		svcPort, portErr := r.resolveServiceParentPort(ctx, ns, resolvedParentName, backendPort)
		if portErr != nil {
			return portErr
		}
		if svcPort > 0 {
			parentRef["port"] = svcPort
		}
	} else {
		gwNS, gwErr := r.resolveGatewayNamespace(ctx, env, ns, resolvedParentName, extractParentRefNamespace(existing))
		if gwErr != nil {
			return gwErr
		}
		if gwNS != "" {
			selectedGatewayNS = gwNS
		}
		if selectedGatewayNS != ns {
			parentRef["namespace"] = selectedGatewayNS
		}
	}

	backendNS := r.backendNamespace(env, ns)
	backendRef := map[string]interface{}{
		"name": fmt.Sprintf("%s-%s", env.Name, svc),
		"port": backendPort,
	}
	if backendNS != "" && backendNS != ns {
		backendRef["namespace"] = backendNS
	}

	rule := map[string]interface{}{
		"matches":     matches,
		"backendRefs": []interface{}{backendRef},
	}

	var filters []interface{}

	// A group member keeps the header: the services it calls route on that
	// same value, and they can only see it if this one receives it.
	if !isServiceParent && env.Spec.Routing.Mode != "subdomain" && env.Labels[LabelPreviewGroup] == "" {
		filters = append(filters, map[string]interface{}{
			"type": "RequestHeaderModifier",
			"requestHeaderModifier": map[string]interface{}{
				"remove": []interface{}{headerKey},
			},
		})
	}

	if env.Spec.Routing.Cookie != nil && env.Spec.Routing.Cookie.Enabled && kind == "HTTPRoute" && env.Spec.Routing.Mode != "subdomain" {
		maxAge := 86400
		if env.Spec.Routing.Cookie.MaxAge > 0 {
			maxAge = env.Spec.Routing.Cookie.MaxAge
		}
		sameSite := "Lax"
		if env.Spec.Routing.Cookie.SameSite != "" {
			sameSite = env.Spec.Routing.Cookie.SameSite
		}

		cookieValue := fmt.Sprintf("%s=%s; Path=/; Max-Age=%d; SameSite=%s", headerKey, headerValue, maxAge, sameSite)
		if sameSite == "None" || env.Spec.Routing.Cookie.Secure {
			cookieValue += "; Secure"
		}

		filters = append(filters, map[string]interface{}{
			"type": "ResponseHeaderModifier",
			"responseHeaderModifier": map[string]interface{}{
				"add": []interface{}{
					map[string]interface{}{
						"name":  "Set-Cookie",
						"value": cookieValue,
					},
				},
			},
		})
	}

	if len(filters) > 0 {
		rule["filters"] = filters
	}

	var rules []interface{}
	if cfg := env.Spec.ServiceConfig; cfg != nil && (cfg.ServiceName == "" || cfg.ServiceName == svc) && cfg.WebSocket != nil && cfg.WebSocket.Enabled && kind == "HTTPRoute" {
		timeout := cfg.WebSocket.Timeout
		if timeout == "" {
			timeout = "0s" // disable timeout by default
		}

		if cfg.WebSocket.Path != "" {
			wsPath := cfg.WebSocket.Path
			if cfg.PathPrefix != "" {
				wsPath = path.Join(cfg.PathPrefix, wsPath)
			}
			wsMatches := []interface{}{}
			for _, m := range matches {
				mMap := m.(map[string]interface{})
				wsMatch := map[string]interface{}{}
				for k, v := range mMap {
					wsMatch[k] = v
				}
				wsMatch["path"] = map[string]interface{}{
					"type":  "PathPrefix",
					"value": wsPath,
				}
				wsMatches = append(wsMatches, wsMatch)
			}

			wsBackendRef := map[string]interface{}{
				"name": fmt.Sprintf("%s-%s", env.Name, svc),
				"port": backendPort,
			}
			if backendNS != "" && backendNS != ns {
				wsBackendRef["namespace"] = backendNS
			}

			wsRule := map[string]interface{}{
				"matches":     wsMatches,
				"backendRefs": []interface{}{wsBackendRef},
				"timeouts": map[string]interface{}{
					"request": timeout,
				},
			}
			if filters, ok := rule["filters"]; ok {
				wsRule["filters"] = filters
			}
			rules = append(rules, wsRule)
		} else {
			rule["timeouts"] = map[string]interface{}{
				"request": timeout,
			}
		}
	}
	rules = append(rules, rule)
	if isServiceParent {
		fallbackPort := backendPort
		if p, ok := parentRef["port"].(int64); ok && p > 0 {
			fallbackPort = p
		}
		rules = append(rules, map[string]interface{}{
			"backendRefs": []interface{}{
				map[string]interface{}{
					"name": resolvedParentName,
					"port": fallbackPort,
				},
			},
		})
	}

	spec := map[string]interface{}{
		"parentRefs": []interface{}{parentRef},
		"rules":      rules,
	}
	if len(hostnames) > 0 {
		spec["hostnames"] = hostnames
	}

	var routeAnnotations map[string]string
	if !isServiceParent {
		routeAnnotations = buildRouteAnnotations(env, hostnames)
		if len(routeAnnotations) > 0 {
			u.SetAnnotations(routeAnnotations)
		}
	}

	if !existingFound {
		u.Object["spec"] = spec
		if err := r.Client.Create(ctx, u); err != nil {
			return fmt.Errorf("failed to create %s for %s: %w", kind, svc, err)
		}
		logger.V(1).Info(fmt.Sprintf("Created %s", kind), "name", routeName, "service", svc)
	} else {
		existingAnn := existing.GetAnnotations()
		mergedAnn := make(map[string]string, len(existingAnn)+len(routeAnnotations))
		for k, v := range existingAnn {
			mergedAnn[k] = v
		}
		for _, k := range managedRouteAnnotationKeys {
			delete(mergedAnn, k)
		}
		for k, v := range routeAnnotations {
			mergedAnn[k] = v
		}
		if len(mergedAnn) == 0 {
			existing.SetAnnotations(nil)
		} else {
			existing.SetAnnotations(mergedAnn)
		}
		existing.Object["spec"] = spec
		if err := r.Client.Update(ctx, existing); err != nil {
			return fmt.Errorf("failed to update %s for %s: %w", kind, svc, err)
		}
		logger.V(1).Info(fmt.Sprintf("Updated %s", kind), "name", routeName, "service", svc)
	}

	if !isServiceParent {
		if err := r.reconcileGatewayTLS(ctx, env, ns, selectedGatewayNS, resolvedParentName, hostnames); err != nil {
			return err
		}
	}

	if backendNS != "" && backendNS != ns {
		if err := r.reconcileReferenceGrant(ctx, env, ns, backendNS); err != nil {
			return err
		}
	}

	oppositeKind := "GRPCRoute"
	oppositeAPIVersion := "gateway.networking.k8s.io/v1"
	if kind == "GRPCRoute" {
		oppositeKind = "HTTPRoute"
		oppositeAPIVersion = "gateway.networking.k8s.io/v1"
	}

	stale := &unstructured.Unstructured{}
	stale.SetAPIVersion(oppositeAPIVersion)
	stale.SetKind(oppositeKind)
	stale.SetName(routeName)
	stale.SetNamespace(ns)
	_ = r.Client.Delete(ctx, stale)

	return nil
}

// reconcileReferenceGrant creates or updates a ReferenceGrant in backendNS
// allowing HTTPRoute and GRPCRoute in ns to reference preview Services in backendNS.
func (r *GatewayRouter) reconcileReferenceGrant(ctx context.Context, env *v1alpha1.Environment, ns, backendNS string) error {
	logger := log.FromContext(ctx).WithName("gateway-router")
	grantName := fmt.Sprintf("diverge-%s-grant", env.Name)
	apiVersion := "gateway.networking.k8s.io/v1beta1"
	kind := "ReferenceGrant"

	services := effectiveChangedServices(env)
	toEntries := make([]interface{}, 0, len(services))
	for _, svc := range services {
		toEntries = append(toEntries, map[string]interface{}{
			"group": "",
			"kind":  "Service",
			"name":  fmt.Sprintf("%s-%s", env.Name, svc),
		})
	}

	spec := map[string]interface{}{
		"from": []interface{}{
			map[string]interface{}{
				"group":     "gateway.networking.k8s.io",
				"kind":      "HTTPRoute",
				"namespace": ns,
			},
			map[string]interface{}{
				"group":     "gateway.networking.k8s.io",
				"kind":      "GRPCRoute",
				"namespace": ns,
			},
		},
		"to": toEntries,
	}

	existing := &unstructured.Unstructured{}
	existing.SetAPIVersion(apiVersion)
	existing.SetKind(kind)

	err := r.Client.Get(ctx, client.ObjectKey{Name: grantName, Namespace: backendNS}, existing)
	if err != nil {
		if meta.IsNoMatchError(err) {
			return fmt.Errorf("ReferenceGrant CRD (gateway.networking.k8s.io/v1beta1) is required for cross-namespace routing from %s to %s: %w", ns, backendNS, err)
		}
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to get ReferenceGrant %s: %w", grantName, err)
		}
		u := &unstructured.Unstructured{}
		u.SetAPIVersion(apiVersion)
		u.SetKind(kind)
		u.SetName(grantName)
		u.SetNamespace(backendNS)
		u.SetLabels(map[string]string{
			"divergedev.com/environment": env.Name,
			"divergedev.com/managed-by":  "diverge",
		})
		u.Object["spec"] = spec
		if err := r.Client.Create(ctx, u); err != nil {
			if meta.IsNoMatchError(err) {
				return fmt.Errorf("ReferenceGrant CRD (gateway.networking.k8s.io/v1beta1) is required for cross-namespace routing from %s to %s: %w", ns, backendNS, err)
			}
			return fmt.Errorf("failed to create ReferenceGrant %s: %w", grantName, err)
		}
		logger.V(1).Info("Created ReferenceGrant", "name", grantName, "namespace", backendNS)
		return nil
	}

	existing.Object["spec"] = spec
	if err := r.Client.Update(ctx, existing); err != nil {
		return fmt.Errorf("failed to update ReferenceGrant %s: %w", grantName, err)
	}
	logger.V(1).Info("Updated ReferenceGrant", "name", grantName, "namespace", backendNS)
	return nil
}

// reconcileHTTPRoute creates or updates a single HTTPRoute.
func (r *GatewayRouter) reconcileHTTPRoute(ctx context.Context, env *v1alpha1.Environment, routeName, svc, ns, parentRefName, headerKey, headerValue string, backendPort int64) error {
	return r.reconcileRoute(ctx, env, "HTTPRoute", "gateway.networking.k8s.io/v1", routeName, svc, ns, parentRefName, headerKey, headerValue, backendPort)
}

// reconcileGRPCRoute creates or updates a single GRPCRoute for gRPC services.
func (r *GatewayRouter) reconcileGRPCRoute(ctx context.Context, env *v1alpha1.Environment, routeName, svc, ns, parentRefName, headerKey, headerValue string, backendPort int64) error {
	return r.reconcileRoute(ctx, env, "GRPCRoute", "gateway.networking.k8s.io/v1", routeName, svc, ns, parentRefName, headerKey, headerValue, backendPort)
}

// resolveParentRef disambiguates whether rawParentRef targets a Kubernetes Service
// (GAMMA east-west mesh) or a Gateway API Gateway (north-south ingress).
func (r *GatewayRouter) resolveParentRef(ctx context.Context, env *v1alpha1.Environment, ns, rawParentRef string, existingRoute *unstructured.Unstructured) (string, bool, error) {
	rawParentRef = strings.TrimSpace(rawParentRef)
	lowerRef := strings.ToLower(rawParentRef)
	if strings.HasPrefix(lowerRef, "service/") {
		return strings.TrimSpace(rawParentRef[len("service/"):]), true, nil
	}
	if strings.HasPrefix(lowerRef, "gateway/") {
		return strings.TrimSpace(rawParentRef[len("gateway/"):]), false, nil
	}

	if env != nil {
		parentKind := strings.TrimSpace(env.Annotations[AnnotationParentKind])
		if strings.EqualFold(parentKind, "service") {
			return rawParentRef, true, nil
		}
		if strings.EqualFold(parentKind, "gateway") {
			return rawParentRef, false, nil
		}
	}

	if r.Client != nil && rawParentRef != "" && isServiceName(rawParentRef) {
		explicitGWNS := ""
		if env != nil {
			explicitGWNS = strings.TrimSpace(env.Annotations["divergedev.com/gateway-namespace"])
		}
		gwNS := explicitGWNS
		if gwNS == "" {
			gwNS = ns
		}
		gw := &unstructured.Unstructured{}
		gw.SetAPIVersion("gateway.networking.k8s.io/v1")
		gw.SetKind("Gateway")
		if err := r.Client.Get(ctx, client.ObjectKey{Name: rawParentRef, Namespace: gwNS}, gw); err == nil {
			return rawParentRef, false, nil
		} else if apierrors.IsForbidden(err) {
			if existingIsSvc, ok := extractParentRefIsService(existingRoute); ok {
				return rawParentRef, existingIsSvc, nil
			}
			return "", false, fmt.Errorf("failed to look up Gateway %s/%s: %w", gwNS, rawParentRef, err)
		} else if meta.IsNoMatchError(err) {
			if existingIsSvc, ok := extractParentRefIsService(existingRoute); ok {
				return rawParentRef, existingIsSvc, nil
			}
		} else if !apierrors.IsNotFound(err) {
			return "", false, fmt.Errorf("failed to look up Gateway %s/%s: %w", gwNS, rawParentRef, err)
		} else if explicitGWNS == "" && ns != "default" {
			// Preserve existing GAMMA Service routes when a local Service matches the unqualified name;
			// otherwise fall back to checking whether a shared Gateway exists in the default namespace.
			localSvc := &unstructured.Unstructured{}
			localSvc.SetAPIVersion("v1")
			localSvc.SetKind("Service")
			if svcErr := r.Client.Get(ctx, client.ObjectKey{Name: rawParentRef, Namespace: ns}, localSvc); svcErr == nil {
				return rawParentRef, true, nil
			} else if !apierrors.IsNotFound(svcErr) && !meta.IsNoMatchError(svcErr) && !apierrors.IsForbidden(svcErr) {
				return "", false, fmt.Errorf("failed to look up Service %s/%s: %w", ns, rawParentRef, svcErr)
			}

			defaultGW := &unstructured.Unstructured{}
			defaultGW.SetAPIVersion("gateway.networking.k8s.io/v1")
			defaultGW.SetKind("Gateway")
			if defErr := r.Client.Get(ctx, client.ObjectKey{Name: rawParentRef, Namespace: "default"}, defaultGW); defErr == nil {
				return rawParentRef, false, nil
			} else if apierrors.IsForbidden(defErr) {
				if existingIsSvc, ok := extractParentRefIsService(existingRoute); ok {
					return rawParentRef, existingIsSvc, nil
				}
				return "", false, fmt.Errorf("failed to look up Gateway default/%s: %w", rawParentRef, defErr)
			} else if !apierrors.IsNotFound(defErr) && !meta.IsNoMatchError(defErr) {
				return "", false, fmt.Errorf("failed to look up Gateway default/%s: %w", rawParentRef, defErr)
			}
		}
	}

	return rawParentRef, isServiceName(rawParentRef), nil
}

// resolveServiceParentPort inspects the baseline Kubernetes Service targeted by a
// GAMMA mesh route so parentRef.port reflects the Service's exposed port even when
// it differs from the preview container/backend port (falling back to fallbackPort
// when the Service does not exist yet or cannot be read).
func (r *GatewayRouter) resolveServiceParentPort(ctx context.Context, ns, serviceName string, fallbackPort int64) (int64, error) {
	if r.Client == nil || serviceName == "" {
		return fallbackPort, nil
	}
	svc := &unstructured.Unstructured{}
	svc.SetAPIVersion("v1")
	svc.SetKind("Service")
	if err := r.Client.Get(ctx, client.ObjectKey{Name: serviceName, Namespace: ns}, svc); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) || apierrors.IsForbidden(err) {
			return fallbackPort, nil
		}
		return 0, fmt.Errorf("failed to look up Service %s/%s: %w", ns, serviceName, err)
	}
	ports, found, err := unstructured.NestedSlice(svc.Object, "spec", "ports")
	if err != nil || !found || len(ports) == 0 {
		return fallbackPort, nil
	}

	var firstPort int64
	var targetPortMatch int64
	for _, rawPort := range ports {
		pm, ok := rawPort.(map[string]interface{})
		if !ok {
			continue
		}
		p, ok := unstructuredInt64(pm["port"])
		if !ok || p <= 0 {
			continue
		}
		if firstPort == 0 {
			firstPort = p
		}
		if fallbackPort > 0 && p == fallbackPort {
			return p, nil
		}
		if fallbackPort > 0 && targetPortMatch == 0 {
			if tp, tpOK := unstructuredInt64(pm["targetPort"]); tpOK && tp == fallbackPort {
				targetPortMatch = p
			}
		}
	}
	if targetPortMatch > 0 {
		return targetPortMatch, nil
	}
	if firstPort > 0 {
		return firstPort, nil
	}
	return fallbackPort, nil
}

func unstructuredInt64(v interface{}) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int32:
		return int64(n), true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}

func resolveCustomExternalDNSHostname(env *v1alpha1.Environment) string {
	if env == nil || len(env.Annotations) == 0 {
		return ""
	}
	if h := strings.TrimSpace(env.Annotations[AnnotationExternalDNSHostname]); h != "" {
		return h
	}
	if h := strings.TrimSpace(env.Annotations["external-dns.alpha.kubernetes.io/hostname"]); h != "" {
		return h
	}
	if ext := strings.TrimSpace(env.Annotations[AnnotationExternalDNS]); ext != "" && !strings.EqualFold(ext, "true") && !strings.EqualFold(ext, "false") {
		return ext
	}
	return ""
}

func buildRouteAnnotations(env *v1alpha1.Environment, hostnames []interface{}) map[string]string {
	if env == nil || len(env.Annotations) == 0 {
		return nil
	}
	out := make(map[string]string)

	for _, key := range []string{
		"external-dns.alpha.kubernetes.io/hostname",
		"external-dns.alpha.kubernetes.io/ttl",
	} {
		if val := strings.TrimSpace(env.Annotations[key]); val != "" {
			out[key] = val
		}
	}

	if h := strings.TrimSpace(env.Annotations[AnnotationExternalDNSHostname]); h != "" {
		out["external-dns.alpha.kubernetes.io/hostname"] = h
	} else if ext := strings.TrimSpace(env.Annotations[AnnotationExternalDNS]); ext != "" && !strings.EqualFold(ext, "false") {
		if strings.EqualFold(ext, "true") {
			if len(hostnames) > 0 {
				out["external-dns.alpha.kubernetes.io/hostname"] = fmt.Sprint(hostnames[0])
			}
		} else {
			out["external-dns.alpha.kubernetes.io/hostname"] = ext
		}
	}

	if len(out) == 0 {
		return nil
	}
	return out
}

// reconcileGatewayTLS propagates cert-manager issuer annotations onto the target
// Gateway only when the Gateway is explicitly dedicated to this environment, and
// reconciles a cert-manager.io/v1 Certificate resource for the preview route hostnames.
func (r *GatewayRouter) reconcileGatewayTLS(ctx context.Context, env *v1alpha1.Environment, ns, selectedGatewayNS, gatewayName string, hostnames []interface{}) error {
	if r.Client == nil || env == nil {
		return nil
	}

	var clusterIssuer, issuer string
	if len(env.Annotations) > 0 {
		clusterIssuer = strings.TrimSpace(env.Annotations[AnnotationClusterIssuer])
		if clusterIssuer == "" {
			clusterIssuer = strings.TrimSpace(env.Annotations["cert-manager.io/cluster-issuer"])
		}
		issuer = strings.TrimSpace(env.Annotations[AnnotationIssuer])
		if issuer == "" {
			issuer = strings.TrimSpace(env.Annotations["cert-manager.io/issuer"])
		}
	}

	gwNS := strings.TrimSpace(selectedGatewayNS)
	if gwNS == "" {
		gwNS = strings.TrimSpace(env.Annotations["divergedev.com/gateway-namespace"])
	}
	if gwNS == "" {
		gwNS = ns
	}

	if gatewayName != "" && (clusterIssuer != "" || issuer != "") {
		gw := &unstructured.Unstructured{}
		gw.SetAPIVersion("gateway.networking.k8s.io/v1")
		gw.SetKind("Gateway")
		if err := r.Client.Get(ctx, client.ObjectKey{Name: gatewayName, Namespace: gwNS}, gw); err == nil {
			if isEnvironmentOwnedGateway(gw, env) {
				gwAnn := gw.GetAnnotations()
				if gwAnn == nil {
					gwAnn = make(map[string]string)
				}
				delete(gwAnn, "cert-manager.io/cluster-issuer")
				delete(gwAnn, "cert-manager.io/issuer")
				if clusterIssuer != "" {
					gwAnn["cert-manager.io/cluster-issuer"] = clusterIssuer
				} else {
					gwAnn["cert-manager.io/issuer"] = issuer
				}
				gw.SetAnnotations(gwAnn)
				if err := r.Client.Update(ctx, gw); err != nil {
					return fmt.Errorf("failed to update Gateway %s/%s TLS annotations: %w", gwNS, gatewayName, err)
				}
			}
		} else if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) && !apierrors.IsForbidden(err) {
			return fmt.Errorf("failed to get Gateway %s/%s for TLS reconciliation: %w", gwNS, gatewayName, err)
		}
	}

	certName := buildCertificateName(ns, env.Name, gwNS)
	if (clusterIssuer == "" && issuer == "") || len(hostnames) == 0 {
		staleCert := &unstructured.Unstructured{}
		staleCert.SetAPIVersion("cert-manager.io/v1")
		staleCert.SetKind("Certificate")
		staleCert.SetName(certName)
		staleCert.SetNamespace(gwNS)
		if err := r.Client.Delete(ctx, staleCert); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) && !apierrors.IsForbidden(err) {
			return fmt.Errorf("failed to delete stale Certificate %s/%s: %w", gwNS, certName, err)
		}
		return nil
	}

	issuerKind := "ClusterIssuer"
	issuerName := clusterIssuer
	if issuerName == "" {
		issuerKind = "Issuer"
		issuerName = issuer
	}

	certSpec := map[string]interface{}{
		"secretName": certName,
		"dnsNames":   hostnames,
		"issuerRef": map[string]interface{}{
			"name":  issuerName,
			"kind":  issuerKind,
			"group": "cert-manager.io",
		},
	}

	certLabels := map[string]string{
		"divergedev.com/environment":           env.Name,
		"divergedev.com/environment-namespace": ns,
		"divergedev.com/managed-by":            "diverge",
	}

	existingCert := &unstructured.Unstructured{}
	existingCert.SetAPIVersion("cert-manager.io/v1")
	existingCert.SetKind("Certificate")
	err := r.Client.Get(ctx, client.ObjectKey{Name: certName, Namespace: gwNS}, existingCert)
	if err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsForbidden(err) {
			return nil
		}
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to get Certificate %s/%s: %w", gwNS, certName, err)
		}
		cert := &unstructured.Unstructured{}
		cert.SetAPIVersion("cert-manager.io/v1")
		cert.SetKind("Certificate")
		cert.SetName(certName)
		cert.SetNamespace(gwNS)
		cert.SetLabels(certLabels)
		cert.Object["spec"] = certSpec
		if err := r.Client.Create(ctx, cert); err != nil {
			if meta.IsNoMatchError(err) || apierrors.IsForbidden(err) {
				return nil
			}
			return fmt.Errorf("failed to create Certificate %s/%s: %w", gwNS, certName, err)
		}
		return nil
	}

	existingCert.SetLabels(certLabels)
	existingCert.Object["spec"] = certSpec
	if err := r.Client.Update(ctx, existingCert); err != nil {
		return fmt.Errorf("failed to update Certificate %s/%s: %w", gwNS, certName, err)
	}
	return nil
}

func buildCertificateName(routeNS, envName, certNS string) string {
	base := fmt.Sprintf("%s-tls", envName)
	if certNS != "" && certNS != routeNS {
		base = fmt.Sprintf("%s-%s-tls", routeNS, envName)
	}
	if len(base) <= 63 {
		return base
	}
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(routeNS+"/"+envName)))[:8]
	suffix := "-" + sum + "-tls"
	prefix := strings.TrimRight(base[:63-len(suffix)], "-")
	if prefix == "" {
		prefix = "env"
	}
	return prefix + suffix
}

// isEnvironmentOwnedGateway returns true only when a Gateway has an explicit,
// environment-specific ownership contract (divergedev.com/environment=<env.Name>
// and divergedev.com/managed-by=diverge), preventing shared or platform-owned
// Gateways from having their annotations mutated.
func isEnvironmentOwnedGateway(gw *unstructured.Unstructured, env *v1alpha1.Environment) bool {
	if gw == nil || env == nil || env.Name == "" {
		return false
	}
	lbls := gw.GetLabels()
	if len(lbls) == 0 {
		return false
	}
	return lbls["divergedev.com/environment"] == env.Name && lbls["divergedev.com/managed-by"] == "diverge"
}

// isServiceName heuristically determines if a parentRef name refers to a
// Kubernetes Service (for GAMMA mesh routing) vs a Gateway.
// Convention: Gateway names contain "gateway" or "waypoint".
func isServiceName(name string) bool {
	lower := strings.ToLower(name)
	return !strings.Contains(lower, "gateway") && !strings.Contains(lower, "waypoint")
}

// Teardown deletes all HTTPRoute, GRPCRoute, Certificate, and ReferenceGrant resources
// associated with the environment by selecting on the divergedev.com/environment label.
func (r *GatewayRouter) Teardown(ctx context.Context, env *v1alpha1.Environment) error {
	scoped, err := r.routerForEnv(ctx, env)
	if err != nil {
		if _, isVal := multicluster.IsValidationError(err); isVal && !multicluster.HasConfirmedRemoteTarget(env) {
			return nil
		}
		return fmt.Errorf("failed to resolve target cluster for gateway teardown: %w", err)
	}
	if scoped != r {
		return scoped.Teardown(ctx, env)
	}

	logger := log.FromContext(ctx).WithName("gateway-router")
	ns := r.namespace(env)

	selector := labels.SelectorFromSet(map[string]string{
		"divergedev.com/environment": env.Name,
		"divergedev.com/managed-by":  "diverge",
	})

	deleted := 0

	certNamespaceSet := map[string]bool{ns: true}
	var certNamespaces []string
	addCertNS := func(candidate string) {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && !certNamespaceSet[candidate] {
			certNamespaceSet[candidate] = true
			certNamespaces = append(certNamespaces, candidate)
		}
	}
	certNamespaces = append(certNamespaces, ns)
	if gwNS := strings.TrimSpace(env.Annotations["divergedev.com/gateway-namespace"]); gwNS != "" {
		addCertNS(gwNS)
	}

	// Delete HTTPRoutes
	var httpRouteList unstructured.UnstructuredList
	httpRouteList.SetAPIVersion("gateway.networking.k8s.io/v1")
	httpRouteList.SetKind("HTTPRouteList")

	if err := r.Client.List(ctx, &httpRouteList,
		client.InNamespace(ns),
		client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return fmt.Errorf("failed to list HTTPRoutes for environment %s: %w", env.Name, err)
	}

	for i := range httpRouteList.Items {
		addCertNS(extractParentRefNamespace(&httpRouteList.Items[i]))
		if err := r.Client.Delete(ctx, &httpRouteList.Items[i]); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("failed to delete HTTPRoute %s: %w", httpRouteList.Items[i].GetName(), err)
			}
		}
		deleted++
	}

	// Delete GRPCRoutes
	var grpcRouteList unstructured.UnstructuredList
	grpcRouteList.SetAPIVersion("gateway.networking.k8s.io/v1")
	grpcRouteList.SetKind("GRPCRouteList")

	if err := r.Client.List(ctx, &grpcRouteList,
		client.InNamespace(ns),
		client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		if !meta.IsNoMatchError(err) {
			return fmt.Errorf("listing GRPCRoutes: %w", err)
		}
	} else {
		for i := range grpcRouteList.Items {
			addCertNS(extractParentRefNamespace(&grpcRouteList.Items[i]))
			if err := r.Client.Delete(ctx, &grpcRouteList.Items[i]); err != nil {
				if client.IgnoreNotFound(err) != nil {
					return fmt.Errorf("failed to delete GRPCRoute %s: %w", grpcRouteList.Items[i].GetName(), err)
				}
			}
			deleted++
		}
	}

	// Delete ReferenceGrants in route namespace and preview namespace (if distinct)
	grantNamespaces := []string{ns}
	if env.Spec.Deploy.Namespace == "create" {
		if previewNS := env.PreviewNamespace(); previewNS != "" && previewNS != ns {
			grantNamespaces = append(grantNamespaces, previewNS)
		}
	}
	for _, grantNS := range grantNamespaces {
		var grantList unstructured.UnstructuredList
		grantList.SetAPIVersion("gateway.networking.k8s.io/v1beta1")
		grantList.SetKind("ReferenceGrantList")

		if err := r.Client.List(ctx, &grantList,
			client.InNamespace(grantNS),
			client.MatchingLabelsSelector{Selector: selector},
		); err != nil {
			if meta.IsNoMatchError(err) {
				break
			}
			return fmt.Errorf("listing ReferenceGrants: %w", err)
		}

		for i := range grantList.Items {
			if err := r.Client.Delete(ctx, &grantList.Items[i]); err != nil {
				if client.IgnoreNotFound(err) != nil {
					return fmt.Errorf("failed to delete ReferenceGrant %s: %w", grantList.Items[i].GetName(), err)
				}
			}
			deleted++
		}
	}

	// Delete cert-manager Certificates in route namespace and resolved gateway namespace (if distinct)
	parentRefName := "diverge-gateway"
	if env.Spec.ServiceConfig != nil && strings.TrimSpace(env.Spec.ServiceConfig.ParentRef) != "" {
		parentRefName = strings.TrimSpace(env.Spec.ServiceConfig.ParentRef)
	}
	if resolvedParentName, isSvcParent, resolveErr := r.resolveParentRef(ctx, env, ns, parentRefName, nil); resolveErr != nil {
		if len(certNamespaces) == 1 {
			return resolveErr
		}
	} else if !isSvcParent {
		if resolvedGWNS, gwErr := r.resolveGatewayNamespace(ctx, env, ns, resolvedParentName, ""); gwErr != nil {
			if len(certNamespaces) == 1 {
				return gwErr
			}
		} else {
			addCertNS(resolvedGWNS)
		}
	}
	for _, certNS := range certNamespaces {
		var certList unstructured.UnstructuredList
		certList.SetAPIVersion("cert-manager.io/v1")
		certList.SetKind("CertificateList")

		certSelector := selector
		if certNS != ns {
			certSelector = labels.SelectorFromSet(map[string]string{
				"divergedev.com/environment":           env.Name,
				"divergedev.com/environment-namespace": ns,
				"divergedev.com/managed-by":            "diverge",
			})
		}

		if err := r.Client.List(ctx, &certList,
			client.InNamespace(certNS),
			client.MatchingLabelsSelector{Selector: certSelector},
		); err != nil {
			if meta.IsNoMatchError(err) || apierrors.IsForbidden(err) {
				break
			}
			return fmt.Errorf("listing Certificates: %w", err)
		}

		for i := range certList.Items {
			if envNS := strings.TrimSpace(certList.Items[i].GetLabels()["divergedev.com/environment-namespace"]); envNS != "" && envNS != ns {
				continue
			}
			if err := r.Client.Delete(ctx, &certList.Items[i]); err != nil {
				if client.IgnoreNotFound(err) != nil {
					return fmt.Errorf("failed to delete Certificate %s: %w", certList.Items[i].GetName(), err)
				}
			}
			deleted++
		}
	}

	logger.Info("Tore down routes",
		"environment", env.Name,
		"deleted", deleted,
	)
	return nil
}

// GetExternalURL returns the environment's external URL by substituting
// {env} in the routing template, or an empty string if none is configured.
func (r *GatewayRouter) GetExternalURL(env *v1alpha1.Environment) string {
	if env.Spec.Routing.ExternalURL != "" {
		return strings.ReplaceAll(env.Spec.Routing.ExternalURL, "{env}", env.Name)
	}
	if env.Spec.Routing.Mode == "subdomain" && env.Spec.Routing.BaseDomain != "" {
		return fmt.Sprintf("https://%s.%s", env.Name, env.Spec.Routing.BaseDomain)
	}
	return ""
}

func effectiveChangedServices(env *v1alpha1.Environment) []string {
	if env == nil {
		return nil
	}
	if len(env.Spec.Deploy.ChangedServices) > 0 {
		return env.Spec.Deploy.ChangedServices
	}
	if env.Spec.ServiceConfig != nil {
		if svc := strings.TrimSpace(env.Spec.ServiceConfig.ServiceName); svc != "" {
			return []string{svc}
		}
	}
	return nil
}

func extractParentRefNamespace(route *unstructured.Unstructured) string {
	if route == nil || route.Object == nil {
		return ""
	}
	parents, found, err := unstructured.NestedSlice(route.Object, "spec", "parentRefs")
	if err != nil || !found || len(parents) == 0 {
		return ""
	}
	if pm, ok := parents[0].(map[string]interface{}); ok {
		if ns, ok := pm["namespace"].(string); ok {
			return strings.TrimSpace(ns)
		}
	}
	return ""
}

func extractParentRefIsService(route *unstructured.Unstructured) (bool, bool) {
	if route == nil || route.Object == nil {
		return false, false
	}
	parents, found, err := unstructured.NestedSlice(route.Object, "spec", "parentRefs")
	if err != nil || !found || len(parents) == 0 {
		return false, false
	}
	pm, ok := parents[0].(map[string]interface{})
	if !ok {
		return false, false
	}
	if kind, ok := pm["kind"].(string); ok && strings.EqualFold(strings.TrimSpace(kind), "Service") {
		return true, true
	}
	return false, true
}

func (r *GatewayRouter) resolveGatewayNamespace(ctx context.Context, env *v1alpha1.Environment, routeNS, gatewayName, existingParentNS string) (string, error) {
	if env != nil {
		if gwNS := strings.TrimSpace(env.Annotations["divergedev.com/gateway-namespace"]); gwNS != "" {
			return gwNS, nil
		}
	}
	if r.Client != nil && routeNS != "default" && gatewayName != "" {
		localGW := &unstructured.Unstructured{}
		localGW.SetAPIVersion("gateway.networking.k8s.io/v1")
		localGW.SetKind("Gateway")
		err := r.Client.Get(ctx, client.ObjectKey{Name: gatewayName, Namespace: routeNS}, localGW)
		if err == nil {
			return routeNS, nil
		}
		if meta.IsNoMatchError(err) || apierrors.IsForbidden(err) {
			if existingParentNS != "" {
				return existingParentNS, nil
			}
			return routeNS, nil
		}
		if !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("failed to look up Gateway %s/%s: %w", routeNS, gatewayName, err)
		}

		defaultGW := &unstructured.Unstructured{}
		defaultGW.SetAPIVersion("gateway.networking.k8s.io/v1")
		defaultGW.SetKind("Gateway")
		defErr := r.Client.Get(ctx, client.ObjectKey{Name: gatewayName, Namespace: "default"}, defaultGW)
		if defErr == nil {
			return "default", nil
		}
		if meta.IsNoMatchError(defErr) || apierrors.IsForbidden(defErr) {
			if existingParentNS != "" {
				return existingParentNS, nil
			}
			return routeNS, nil
		}
		if !apierrors.IsNotFound(defErr) {
			return "", fmt.Errorf("failed to look up Gateway default/%s: %w", gatewayName, defErr)
		}
	}
	return routeNS, nil
}

// namespace returns the target namespace for routing resources.
func (r *GatewayRouter) namespace(env *v1alpha1.Environment) string {
	if r.Namespace != "" {
		return r.Namespace
	}
	return env.Namespace
}

// backendNamespace returns the namespace where the preview Service is deployed.
func (r *GatewayRouter) backendNamespace(env *v1alpha1.Environment, routeNS string) string {
	if env.Spec.Deploy.Namespace == "create" {
		return env.PreviewNamespace()
	}
	return routeNS
}
