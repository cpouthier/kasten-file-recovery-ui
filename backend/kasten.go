package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	rpGVR  = schema.GroupVersionResource{Group: "apps.kio.kasten.io", Version: "v1alpha1", Resource: "restorepoints"}
	frsGVR = schema.GroupVersionResource{Group: "datamover.kio.kasten.io", Version: "v1alpha1", Resource: "filerecoverysessions"}
)

const (
	// File Recovery Sessions only work on exported restore points that carry
	// volume data, appConfigOnly exports have no volume to mount.
	exportedSelector = "k10.kasten.io/exportType,k10.kasten.io/exportType!=appConfigOnly"

	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "kasten-file-recovery-ui"
	instanceLabel  = "kasten-file-recovery-ui/instance"
	userAnnotation = "kasten-file-recovery-ui/user"
)

type restorePoint struct {
	Name          string    `json:"name"`
	Namespace     string    `json:"namespace"`
	Time          time.Time `json:"time"`
	Policy        string    `json:"policy"`
	ExportProfile string    `json:"exportProfile"`
	ExportType    string    `json:"exportType"`
}

func restorePointFrom(u *unstructured.Unstructured) restorePoint {
	l := u.GetLabels()
	rp := restorePoint{
		Name:          u.GetName(),
		Namespace:     u.GetNamespace(),
		Time:          u.GetCreationTimestamp().Time,
		Policy:        l["k10.kasten.io/policyName"],
		ExportProfile: l["k10.kasten.io/exportProfile"],
		ExportType:    l["k10.kasten.io/exportType"],
	}
	if s, ok, _ := unstructured.NestedString(u.Object, "status", "actionTime"); ok {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			rp.Time = t
		}
	}
	return rp
}

// listRestorePoints returns the exported restore points of ns (all namespaces
// when ns is empty), newest first.
func (s *server) listRestorePoints(ctx context.Context, ns string) ([]restorePoint, error) {
	list, err := s.dyn.Resource(rpGVR).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: exportedSelector})
	if err != nil {
		return nil, err
	}
	out := make([]restorePoint, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, restorePointFrom(&list.Items[i]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out, nil
}

func (s *server) getRestorePoint(ctx context.Context, ns, name string) (*restorePoint, error) {
	u, err := s.dyn.Resource(rpGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if t := u.GetLabels()["k10.kasten.io/exportType"]; t == "" || t == "appConfigOnly" {
		return nil, fmt.Errorf("restore point %s has no exported volume data", name)
	}
	rp := restorePointFrom(u)
	return &rp, nil
}

type pvcInfo struct {
	Name         string `json:"name"`
	VolumeMode   string `json:"volumeMode"`
	Size         string `json:"size"`
	StorageClass string `json:"storageClass"`
	// Exists is false when the PVC was deleted from the namespace since the
	// backup. Files can still be browsed and downloaded, not restored.
	Exists bool `json:"exists"`
}

// restorePointPVCs reads the PVCs captured in a restore point from its
// details subresource.
func (s *server) restorePointPVCs(ctx context.Context, ns, name string) ([]pvcInfo, error) {
	u, err := s.dyn.Resource(rpGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{}, "details")
	if err != nil {
		return nil, err
	}
	artifacts, _, _ := unstructured.NestedSlice(u.Object, "status", "restorePointDetails", "artifacts")
	live := map[string]bool{}
	if pvcs, err := s.cs.CoreV1().PersistentVolumeClaims(ns).List(ctx, metav1.ListOptions{}); err == nil {
		for _, p := range pvcs.Items {
			live[p.Name] = true
		}
	}
	seen := map[string]bool{}
	out := []pvcInfo{}
	for _, a := range artifacts {
		m, ok := a.(map[string]any)
		if !ok {
			continue
		}
		spec, _, _ := unstructured.NestedMap(m, "meta", "spec")
		if spec["resource"] != "persistentvolumeclaims" {
			continue
		}
		pvcName, _ := spec["name"].(string)
		if pvcName == "" || seen[pvcName] {
			continue
		}
		seen[pvcName] = true
		info := pvcInfo{Name: pvcName, VolumeMode: "Filesystem", Exists: live[pvcName]}
		if raw, ok := spec["config"].(string); ok {
			var pvc corev1.PersistentVolumeClaim
			if json.Unmarshal([]byte(raw), &pvc) == nil {
				if pvc.Spec.VolumeMode != nil {
					info.VolumeMode = string(*pvc.Spec.VolumeMode)
				}
				if q, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
					info.Size = q.String()
				}
				if pvc.Spec.StorageClassName != nil {
					info.StorageClass = *pvc.Spec.StorageClassName
				}
			}
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *server) createFRS(ctx context.Context, ns, rp, pvc, publicKey, user string) (string, error) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "datamover.kio.kasten.io/v1alpha1",
		"kind":       "FileRecoverySession",
		"metadata": map[string]any{
			"generateName": "frs-ui-",
			"namespace":    ns,
			"labels":       map[string]any{managedByLabel: managedByValue, instanceLabel: s.cfg.instance},
			"annotations":  map[string]any{userAnnotation: user},
		},
		"spec": map[string]any{
			"volumes": []any{map[string]any{"restorePointName": rp, "pvcName": pvc}},
			"transports": map[string]any{
				"sftp": map[string]any{"userPublicKey": publicKey},
			},
		},
	}}
	created, err := s.dyn.Resource(frsGVR).Namespace(ns).Create(ctx, obj, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	return created.GetName(), nil
}

func (s *server) deleteFRS(ctx context.Context, ns, name string) error {
	err := s.dyn.Resource(frsGVR).Namespace(ns).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

type condition struct {
	Type    string    `json:"type"`
	Status  string    `json:"status"`
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
	Time    time.Time `json:"time"`
}

type sftpTransport struct {
	Service          string
	ServiceNamespace string
	Port             int
	HostKey          string
	Fingerprint      string
}

type frsStatus struct {
	State      string
	Conditions []condition
	Expiry     time.Time
	Transport  *sftpTransport
}

func readFRSStatus(u *unstructured.Unstructured) frsStatus {
	st := frsStatus{}
	st.State, _, _ = unstructured.NestedString(u.Object, "status", "state")
	if st.State == "" {
		st.State = "Starting"
	}
	if s, ok, _ := unstructured.NestedString(u.Object, "status", "expiryTime"); ok {
		st.Expiry, _ = time.Parse(time.RFC3339, s)
	}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		cond := condition{}
		cond.Type, _ = m["type"].(string)
		cond.Status, _ = m["status"].(string)
		cond.Reason, _ = m["reason"].(string)
		cond.Message, _ = m["message"].(string)
		if t, ok := m["lastTransitionTime"].(string); ok {
			cond.Time, _ = time.Parse(time.RFC3339, t)
		}
		st.Conditions = append(st.Conditions, cond)
	}
	if sftp, ok, _ := unstructured.NestedMap(u.Object, "status", "transports", "sftp"); ok {
		tr := &sftpTransport{}
		tr.Service, _ = sftp["serviceName"].(string)
		tr.ServiceNamespace, _ = sftp["serviceNamespace"].(string)
		tr.HostKey, _ = sftp["hostKeySignature"].(string)
		tr.Fingerprint, _ = sftp["hostKeyFingerprint"].(string)
		switch p := sftp["portNumber"].(type) {
		case int64:
			tr.Port = int(p)
		case float64:
			tr.Port = int(p)
		}
		if tr.Service != "" && tr.HostKey != "" && tr.Port > 0 {
			st.Transport = tr
		}
	}
	return st
}

// failureMessage returns the most useful message of a failed session.
func (st frsStatus) failureMessage() string {
	msgs := []string{}
	for _, c := range st.Conditions {
		if c.Status == "False" && c.Message != "" {
			msgs = append(msgs, c.Message)
		}
	}
	if len(msgs) == 0 && len(st.Conditions) > 0 {
		msgs = append(msgs, st.Conditions[len(st.Conditions)-1].Message)
	}
	return strings.Join(msgs, "; ")
}
