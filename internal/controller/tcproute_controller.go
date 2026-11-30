/*
Copyright 2025.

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

package controller

import (
	"context"
	"maps"
	"reflect"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// TCPRouteReconciler reconciles a TCPRoute object
type TCPRouteReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=tcproutes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=securitypolicies,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the TCPRoute object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.1/pkg/reconcile
func (r *TCPRouteReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	log.Info("Reconciling TCPRoute", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name)

	// Fetch the TCPRoute that triggered this reconciliation
	var tcproute gatewayv1.TCPRoute
	if err := r.Get(ctx, req.NamespacedName, &tcproute); err != nil {
		log.Error(err, "unable to fetch TCPRoute")
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Define gatewayApiResource for use in get/create/update SecurityPolicy functions
	gatewayApiResource := gatewayApiResource{
		Name:      tcproute.Name,
		Namespace: tcproute.Namespace,
		Kind:      tcproute.GetObjectKind().GroupVersionKind().Kind,
	}

	// Examine DeletionTimestamp to determine if object is under deletion
	if tcproute.DeletionTimestamp.IsZero() {
		// The object is not being deleted, so if it does not have our finalizer,
		// then let's add the finalizer and update the object. This is equivalent
		// to registering our finalizer.
		if !controllerutil.ContainsFinalizer(&tcproute, FinalizerSecurityPolicy) &&
			(tcproute.Annotations[AnnotationSecurityPolicyDefaultAction] != "" ||
				tcproute.Annotations[AnnotationSecurityPolicyLists] != "" ||
				tcproute.Annotations[AnnotationSecurityPolicyAddresses] != "" ||
				tcproute.Annotations[AnnotationSecurityPolicyCountries] != "") {
			log.Info("Add Finalizer", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name)
			controllerutil.AddFinalizer(&tcproute, FinalizerSecurityPolicy)
			if err := r.Update(ctx, &tcproute); err != nil {
				return ctrl.Result{}, err
			}
		}
	} else {
		// The object is being deleted
		log.Info("TCPRoute deletion in progress", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name)
		// our finalizer is present, so let's handle any external dependency
		securityPolicy, err := getSecurityPolicy(ctx, r.Client, gatewayApiResource)
		if err == nil {
			if err := deleteSecurityPolicy(ctx, r.Client, gatewayApiResource); err != nil {
				log.Info("Failed to delete SecurityPolicy", "SecurityPolicy.Name", securityPolicy.Name)
				return ctrl.Result{}, err
			}
		}
		// remove our finalizer from the list and update it.
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var latest gatewayv1.TCPRoute
			// Get the latest version of the TCPRoute object.
			if err := r.Get(ctx, req.NamespacedName, &latest); err != nil {
				// If the object is already gone, nothing to do
				if client.IgnoreNotFound(err) == nil {
					return nil
				}
				return err
			}

			controllerutil.RemoveFinalizer(&latest, FinalizerSecurityPolicy)
			// Try to update. Return error to RetryOnConflict which wil trigger a new attempt if object is stale.
			return r.Update(ctx, &latest)
		})
		if err != nil {
			// Ignore not found errors - the object might have been deleted by another reconciliation
			if client.IgnoreNotFound(err) != nil {
				log.Error(err, "Failed to remove finalizer for", "TCPRoute", req.NamespacedName)
				return ctrl.Result{}, err
			}
			log.Info("TCPRoute already deleted", "name", req.NamespacedName)
		} else {
			log.Info("Removed finalizer from TCPRoute", "name", req.NamespacedName)
		}
		// Stop reconciliation as the item is being deleted
		return ctrl.Result{}, nil
	}

	// Delete SecurityPolicy if relevant annotations are removed from TCPRoute
	if tcproute.Annotations[AnnotationSecurityPolicyDefaultAction] == "" &&
		tcproute.Annotations[AnnotationSecurityPolicyLists] == "" &&
		tcproute.Annotations[AnnotationSecurityPolicyAddresses] == "" &&
		tcproute.Annotations[AnnotationSecurityPolicyCountries] == "" {
		// Only delete if a SecurityPolicy actually exists
		if _, err := getSecurityPolicy(ctx, r.Client, gatewayApiResource); err == nil {
			log.Info("Relevant annotations removed from TCPRoute, deleting associated SecurityPolicy", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name)
			if err := deleteSecurityPolicy(ctx, r.Client, gatewayApiResource); err != nil {
				log.Info("Failed to delete SecurityPolicy", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name, "Error", err)
				return ctrl.Result{}, err
			}
			log.Info("Deleted SecurityPolicy for TCPRoute", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name)
		}

		// Remove our finalizer and the annotations we manage.
		// Only patch when there is something to remove, otherwise the resulting
		// update event re-triggers reconciliation and loops.
		if controllerutil.ContainsFinalizer(&tcproute, FinalizerSecurityPolicy) ||
			tcproute.Annotations[AnnotationSecurityPolicyLastUpdated] != "" ||
			tcproute.Annotations[AnnotationSecurityPolicyManagedBy] != "" ||
			tcproute.Annotations[AnnotationSecurityPolicyGateway] != "" {
			deepCopyTCPRoute := tcproute.DeepCopy()
			controllerutil.RemoveFinalizer(&tcproute, FinalizerSecurityPolicy)
			delete(tcproute.Annotations, AnnotationSecurityPolicyLastUpdated)
			delete(tcproute.Annotations, AnnotationSecurityPolicyManagedBy)
			delete(tcproute.Annotations, AnnotationSecurityPolicyGateway)
			if err := r.Patch(ctx, &tcproute, client.MergeFrom(deepCopyTCPRoute)); err != nil {
				log.Error(err, "unable to remove finalizer and managed annotations from TCPRoute", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name)
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// Get SecurityPolicy associated with this TCPRoute
	securityPolicy, err := getSecurityPolicy(ctx, r.Client, gatewayApiResource)
	if err != nil {
		log.Info("Unable to fetch SecurityPolicy for TCPRoute", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name, "Error", err)
	}

	// Create SecurityPolicy if it does not exist
	if securityPolicy.Name == "" {
		securityPolicy, err = createSecurityPolicy(ctx, r.Client, gatewayApiResource)
		if err != nil {
			log.Info("Unable to create SecurityPolicy for TCPRoute", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name, "Error", err)
			return ctrl.Result{}, err
		}
		log.Info("Created SecurityPolicy for TCPRoute", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name)
	}

	// Get annotations from TCPRoute
	annotations := maps.Clone(tcproute.Annotations)

	// Envoy Gateway rejects the whole SecurityPolicy if a TCPRoute target uses
	// clientIPGeoLocations, so drop countries and keep the CIDR rules enforced
	if annotations[AnnotationSecurityPolicyCountries] != "" {
		log.Info("Countries annotation is not supported for TCPRoute, ignoring it", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name)
		delete(annotations, AnnotationSecurityPolicyCountries)
	}

	// Update SecurityPolicy based on annotations
	if err := updateSecurityPolicy(ctx, r.Client, securityPolicy, annotations); err != nil {
		log.Info("Reconciling TCPRoute failed!", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name, "Error", err)
		return ctrl.Result{}, nil
	}

	// Create a patch to update mandatory annotations
	deepCopyTCPRoute := tcproute.DeepCopy()
	tcproute.Annotations[AnnotationSecurityPolicyLastUpdated] = time.Now().Format(time.RFC3339)
	tcproute.Annotations[AnnotationSecurityPolicyManagedBy] = SecurityPolicyOwner
	tcproute.Annotations[AnnotationSecurityPolicyGateway] = DefaultAPIGatewayName
	// Apply the patch
	if err := r.Patch(ctx, &tcproute, client.MergeFrom(deepCopyTCPRoute)); err != nil {
		log.Error(err, "unable to patch TCPRoute with mandatory annotations", "TCPRoute.Namespace", req.Namespace, "TCPRoute.Name", req.Name)
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
// The controller is skipped if the TCPRoute v1 CRD is not installed.
func (r *TCPRouteReconciler) SetupWithManager(mgr ctrl.Manager) error {
	gk := schema.GroupKind{Group: gatewayv1.GroupVersion.Group, Kind: "TCPRoute"}
	if _, err := mgr.GetRESTMapper().RESTMapping(gk, gatewayv1.GroupVersion.Version); err != nil {
		if meta.IsNoMatchError(err) {
			mgr.GetLogger().Info("TCPRoute v1 CRD not installed, skipping TCPRoute controller")
			return nil
		}
		return err
	}

	// Predicate that filters updates where only annotations changed
	annotationChangedPredicate := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {

			oldObjAnnotationSecurityPolicyDefaultAction := e.ObjectOld.GetAnnotations()[AnnotationSecurityPolicyDefaultAction]
			newObjAnnotationSecurityPolicyDefaultAction := e.ObjectNew.GetAnnotations()[AnnotationSecurityPolicyDefaultAction]

			oldObjAnnotationSecurityPolicyLists := e.ObjectOld.GetAnnotations()[AnnotationSecurityPolicyLists]
			newObjAnnotationSecurityPolicyLists := e.ObjectNew.GetAnnotations()[AnnotationSecurityPolicyLists]

			oldObjAnnotationSecurityPolicyAddresses := e.ObjectOld.GetAnnotations()[AnnotationSecurityPolicyAddresses]
			newObjAnnotationSecurityPolicyAddresses := e.ObjectNew.GetAnnotations()[AnnotationSecurityPolicyAddresses]

			oldObjAnnotationSecurityPolicyCountries := e.ObjectOld.GetAnnotations()[AnnotationSecurityPolicyCountries]
			newObjAnnotationSecurityPolicyCountries := e.ObjectNew.GetAnnotations()[AnnotationSecurityPolicyCountries]

			newdObjAnnotationSecurityPolicyLastUpdated := e.ObjectNew.GetAnnotations()[AnnotationSecurityPolicyLastUpdated]

			// Trigger reconciliation if relevant annotations have changed
			return !reflect.DeepEqual(oldObjAnnotationSecurityPolicyDefaultAction, newObjAnnotationSecurityPolicyDefaultAction) ||
				!reflect.DeepEqual(oldObjAnnotationSecurityPolicyLists, newObjAnnotationSecurityPolicyLists) ||
				!reflect.DeepEqual(oldObjAnnotationSecurityPolicyAddresses, newObjAnnotationSecurityPolicyAddresses) ||
				!reflect.DeepEqual(oldObjAnnotationSecurityPolicyCountries, newObjAnnotationSecurityPolicyCountries) ||
				newdObjAnnotationSecurityPolicyLastUpdated == "" ||
				!reflect.DeepEqual(e.ObjectOld.GetDeletionTimestamp(), e.ObjectNew.GetDeletionTimestamp())
		},
		CreateFunc: func(e event.CreateEvent) bool {
			// Trigger reconciliation if relevant annotations are present
			return e.Object.GetAnnotations()[AnnotationSecurityPolicyDefaultAction] != "" ||
				e.Object.GetAnnotations()[AnnotationSecurityPolicyLists] != "" ||
				e.Object.GetAnnotations()[AnnotationSecurityPolicyAddresses] != "" ||
				e.Object.GetAnnotations()[AnnotationSecurityPolicyCountries] != ""
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return false
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return false
		},
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&gatewayv1.TCPRoute{}).
		Named("tcproute").
		WithEventFilter(annotationChangedPredicate).
		Complete(r)
}
