package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
)

const (
	scaledLabel        = "kasten-file-recovery-ui/scaled-down"
	replicasAnnotation = "kasten-file-recovery-ui/replicas"
	helperMountPath    = "/data"
	podWaitTimeout     = 5 * time.Minute
	restoreTimeout     = 6 * time.Hour
)

type mountTarget struct {
	Pod       string `json:"pod"`
	Container string `json:"container"`
	MountPath string `json:"mountPath"`
	SubPath   string `json:"subPath,omitempty"`
	ReadOnly  bool   `json:"readOnly"`
}

type workloadRef struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Replicas int32  `json:"replicas"`
}

// restoreTargets describes how the live PVC can be written to.
type restoreTargets struct {
	PVCExists bool          `json:"pvcExists"`
	Mounts    []mountTarget `json:"mounts"`
	// Workload owns every pod mounting the PVC, it is scaled down for a
	// helper pod restore when the CSI driver refuses a second mount.
	Workload *workloadRef `json:"workload,omitempty"`
	// OtherPods mount the PVC without a known owner (bare pods, operators),
	// they prevent a helper pod restore.
	OtherPods []string `json:"otherPods"`
	CanExec   bool     `json:"canExec"`
	CanHelper bool     `json:"canHelper"`
	// Methods turned off in the Helm values.
	ExecEnabled   bool `json:"execEnabled"`
	HelperEnabled bool `json:"helperEnabled"`
}

func podUsesPVC(p *corev1.Pod, pvc string) (string, bool) {
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == pvc {
			return v.Name, true
		}
	}
	return "", false
}

// podsUsingPVC returns the pods that still hold the PVC, terminating ones
// included since their volume is not released yet.
func (s *server) podsUsingPVC(ctx context.Context, ns, pvc string) ([]corev1.Pod, error) {
	pods, err := s.cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := []corev1.Pod{}
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if _, ok := podUsesPVC(&p, pvc); ok {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *server) ownerWorkload(ctx context.Context, p *corev1.Pod) *workloadRef {
	ref := metav1.GetControllerOf(p)
	if ref == nil {
		return nil
	}
	switch ref.Kind {
	case "StatefulSet":
		sts, err := s.cs.AppsV1().StatefulSets(p.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
		if err != nil {
			return nil
		}
		return &workloadRef{Kind: "StatefulSet", Name: sts.Name, Replicas: ptrValue(sts.Spec.Replicas, 1)}
	case "ReplicaSet":
		rs, err := s.cs.AppsV1().ReplicaSets(p.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
		if err != nil {
			return nil
		}
		dref := metav1.GetControllerOf(rs)
		if dref == nil || dref.Kind != "Deployment" {
			return nil
		}
		d, err := s.cs.AppsV1().Deployments(p.Namespace).Get(ctx, dref.Name, metav1.GetOptions{})
		if err != nil {
			return nil
		}
		return &workloadRef{Kind: "Deployment", Name: d.Name, Replicas: ptrValue(d.Spec.Replicas, 1)}
	}
	return nil
}

func ptrValue(p *int32, def int32) int32 {
	if p == nil {
		return def
	}
	return *p
}

func (s *server) restoreTargets(ctx context.Context, ns, pvc string) (*restoreTargets, error) {
	t := &restoreTargets{Mounts: []mountTarget{}, OtherPods: []string{}, ExecEnabled: s.cfg.execEnabled, HelperEnabled: s.cfg.helperEnabled}
	if _, err := s.cs.CoreV1().PersistentVolumeClaims(ns).Get(ctx, pvc, metav1.GetOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return t, nil
		}
		return nil, err
	}
	t.PVCExists = true
	pods, err := s.podsUsingPVC(ctx, ns, pvc)
	if err != nil {
		return nil, err
	}
	for i := range pods {
		p := &pods[i]
		if p.Labels[managedByLabel] == managedByValue {
			continue
		}
		w := s.ownerWorkload(ctx, p)
		switch {
		case w == nil:
			t.OtherPods = append(t.OtherPods, p.Name)
		case t.Workload == nil:
			t.Workload = w
		case t.Workload.Kind != w.Kind || t.Workload.Name != w.Name:
			t.OtherPods = append(t.OtherPods, p.Name)
		}
		if p.Status.Phase != corev1.PodRunning || p.DeletionTimestamp != nil {
			continue
		}
		vol, _ := podUsesPVC(p, pvc)
		readOnlyClaim := false
		for _, v := range p.Spec.Volumes {
			if v.Name == vol && v.PersistentVolumeClaim.ReadOnly {
				readOnlyClaim = true
			}
		}
		for _, c := range p.Spec.Containers {
			for _, m := range c.VolumeMounts {
				if m.Name != vol {
					continue
				}
				mt := mountTarget{Pod: p.Name, Container: c.Name, MountPath: m.MountPath, SubPath: m.SubPath, ReadOnly: m.ReadOnly || readOnlyClaim}
				t.Mounts = append(t.Mounts, mt)
				if !mt.ReadOnly && s.cfg.execEnabled {
					t.CanExec = true
				}
			}
		}
	}
	t.CanHelper = s.cfg.helperEnabled && len(t.OtherPods) == 0
	return t, nil
}

type restoreRequest struct {
	Paths       []string `json:"paths"`
	Destination string   `json:"destination"` // original | folder
	Method      string   `json:"method"`      // exec | helper
	Pod         string   `json:"pod"`
	Container   string   `json:"container"`
	MountPath   string   `json:"mountPath"`
}

type restoreJob struct {
	mu          sync.Mutex
	phase       string
	step        string
	destination string
	err         string
	logs        []string
	started     time.Time
	finished    time.Time
	totalFiles  int
	totalBytes  int64
	files       atomic.Int64
	bytes       atomic.Int64
}

type jobView struct {
	Phase       string     `json:"phase"`
	Step        string     `json:"step"`
	Destination string     `json:"destination,omitempty"`
	Error       string     `json:"error,omitempty"`
	Log         []string   `json:"log"`
	Started     time.Time  `json:"started"`
	Finished    *time.Time `json:"finished,omitempty"`
	Files       int64      `json:"files"`
	Bytes       int64      `json:"bytes"`
	TotalFiles  int        `json:"totalFiles"`
	TotalBytes  int64      `json:"totalBytes"`
}

func (j *restoreJob) view() jobView {
	j.mu.Lock()
	defer j.mu.Unlock()
	v := jobView{
		Phase: j.phase, Step: j.step, Destination: j.destination, Error: j.err,
		Log: append([]string{}, j.logs...), Started: j.started,
		Files: j.files.Load(), Bytes: j.bytes.Load(), TotalFiles: j.totalFiles, TotalBytes: j.totalBytes,
	}
	if !j.finished.IsZero() {
		f := j.finished
		v.Finished = &f
	}
	return v
}

func (j *restoreJob) running() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.phase == "Running"
}

func (j *restoreJob) logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	j.mu.Lock()
	defer j.mu.Unlock()
	j.step = msg
	j.logs = append(j.logs, time.Now().UTC().Format("15:04:05")+"  "+msg)
}

// startRestore runs the restore in the background, the UI polls the
// session to follow it.
func (s *server) startRestore(sess *session, req restoreRequest) (*restoreJob, error) {
	sess.mu.Lock()
	if sess.job != nil && sess.job.running() {
		sess.mu.Unlock()
		return nil, errors.New("a restore is already running in this session")
	}
	job := &restoreJob{phase: "Running", started: time.Now()}
	sess.job = job
	sess.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), restoreTimeout)
		defer cancel()
		err := s.runRestore(ctx, sess, req, job)
		if err != nil {
			job.logf("Failed: %v", err)
		} else {
			job.logf("Restore completed")
		}
		job.mu.Lock()
		job.finished = time.Now()
		if err != nil {
			job.phase, job.err = "Failed", err.Error()
		} else {
			job.phase = "Succeeded"
		}
		job.mu.Unlock()
		log.Printf("session %s: restore %s (%d files, %d bytes) to %s", sess.ID, strings.ToLower(job.view().Phase), job.files.Load(), job.bytes.Load(), job.destination)
	}()
	return job, nil
}

func (s *server) runRestore(ctx context.Context, sess *session, req restoreRequest, job *restoreJob) error {
	if len(req.Paths) == 0 {
		return errors.New("nothing selected")
	}
	folder := ""
	if req.Destination == "folder" {
		folder = "restored-" + time.Now().UTC().Format("20060102-150405")
	}
	targets, err := s.restoreTargets(ctx, sess.Namespace, sess.PVC)
	if err != nil {
		return err
	}
	if !targets.PVCExists {
		return fmt.Errorf("PVC %s no longer exists in namespace %s", sess.PVC, sess.Namespace)
	}

	// Map volume paths to names inside the destination directory.
	subPath := "/"
	var mount *mountTarget
	if (req.Method == "exec" && !s.cfg.execEnabled) || (req.Method == "helper" && !s.cfg.helperEnabled) {
		return fmt.Errorf("the %s restore method is disabled on this installation", req.Method)
	}
	if req.Method == "exec" {
		for i := range targets.Mounts {
			m := &targets.Mounts[i]
			if m.Pod == req.Pod && m.Container == req.Container && m.MountPath == req.MountPath {
				mount = m
			}
		}
		if mount == nil {
			return fmt.Errorf("%s/%s no longer mounts the volume at %s", req.Pod, req.Container, req.MountPath)
		}
		if mount.ReadOnly {
			return fmt.Errorf("the volume is mounted read-only in %s/%s", mount.Pod, mount.Container)
		}
		subPath = cleanRel(mount.SubPath)
		for _, p := range req.Paths {
			p = cleanRel(p)
			if subPath != "/" && p != subPath && !strings.HasPrefix(p, subPath+"/") {
				return fmt.Errorf("%s is outside of the subPath %s mounted by %s/%s, use a temporary pod instead", p, subPath, mount.Pod, mount.Container)
			}
		}
	} else if req.Method != "helper" {
		return fmt.Errorf("unknown method %q", req.Method)
	}
	nameOf := func(rel string) string {
		if subPath != "/" {
			if !strings.HasPrefix(rel, subPath+"/") {
				return ""
			}
			rel = strings.TrimPrefix(rel, subPath)
		}
		name := strings.TrimPrefix(rel, "/")
		if name == "" || folder == "" {
			return name
		}
		return folder + "/" + name
	}

	c, err := s.sftpClient(ctx, sess)
	if err != nil {
		return err
	}
	job.logf("Listing the selected files in restore point %s", sess.RestorePoint)
	p, err := buildPlan(ctx, c, sess, req.Paths, folder != "")
	if err != nil {
		return err
	}
	job.mu.Lock()
	job.totalFiles, job.totalBytes = p.files, p.bytes
	job.mu.Unlock()
	job.logf("%d files, %s to restore", p.files, humanBytes(p.bytes))
	for _, sk := range p.skipped {
		job.logf("Skipped %s (device, socket or FIFO)", sk)
	}

	pod, container, dest := "", "", ""
	if req.Method == "exec" {
		pod, container, dest = mount.Pod, mount.Container, mount.MountPath
		job.mu.Lock()
		job.destination = fmt.Sprintf("%s/%s:%s", pod, container, path.Join(dest, folder))
		job.mu.Unlock()
	} else {
		if !targets.CanHelper {
			return fmt.Errorf("the PVC is also mounted by %s, stop them first", strings.Join(targets.OtherPods, ", "))
		}
		if targets.Workload != nil {
			w := targets.Workload
			job.logf("Scaling %s %s down from %d to 0 replica", w.Kind, w.Name, w.Replicas)
			if err := s.scaleDown(ctx, sess.Namespace, w); err != nil {
				return err
			}
			defer func() {
				cctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				job.logf("Scaling %s %s back to %d replica(s)", w.Kind, w.Name, w.Replicas)
				if err := s.scaleBack(cctx, sess.Namespace, w.Kind, w.Name, w.Replicas); err != nil {
					job.logf("Could not scale %s %s back: %v", w.Kind, w.Name, err)
				}
			}()
			job.logf("Waiting for the pods to release the volume")
			if err := s.waitPVCReleased(ctx, sess.Namespace, sess.PVC); err != nil {
				return err
			}
		}
		job.logf("Starting a temporary pod that mounts PVC %s", sess.PVC)
		helper, err := s.startHelperPod(ctx, sess.Namespace, sess.PVC)
		if err != nil {
			return err
		}
		defer func() {
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			job.logf("Deleting temporary pod %s", helper)
			s.deleteHelperPod(cctx, sess.Namespace, helper)
		}()
		pod, container, dest = helper, "restore", helperMountPath
		job.mu.Lock()
		job.destination = fmt.Sprintf("PVC %s:%s", sess.PVC, path.Join("/", folder))
		job.mu.Unlock()
	}

	job.logf("Writing to %s", job.view().Destination)
	pr, pw := io.Pipe()
	go func() {
		err := writeTar(ctx, c, sess, p, nameOf, pw, func() { job.files.Add(1) }, func(n int64) { job.bytes.Add(n) })
		_ = pw.CloseWithError(err)
	}()
	err = s.execStream(ctx, sess.Namespace, pod, container, []string{"tar", "-x", "-f", "-", "-C", dest}, pr)
	_ = pr.CloseWithError(errors.New("restore stopped"))
	if err != nil {
		if strings.Contains(err.Error(), "executable file not found") || strings.Contains(err.Error(), "no such file or directory") && strings.Contains(err.Error(), "tar") {
			return fmt.Errorf("tar is not available in container %s/%s, use a temporary pod instead", pod, container)
		}
		return err
	}
	job.logf("Restored %d files (%s)", job.files.Load(), humanBytes(job.bytes.Load()))
	return nil
}

func (s *server) patchWorkloadMeta(ctx context.Context, ns, kind, name string, replicas *int32) error {
	meta := map[string]any{
		"labels":      map[string]any{scaledLabel: nil},
		"annotations": map[string]any{replicasAnnotation: nil},
	}
	if replicas != nil {
		meta["labels"] = map[string]any{scaledLabel: s.cfg.instance}
		meta["annotations"] = map[string]any{replicasAnnotation: strconv.Itoa(int(*replicas))}
	}
	body, _ := json.Marshal(map[string]any{"metadata": meta})
	var err error
	switch kind {
	case "Deployment":
		_, err = s.cs.AppsV1().Deployments(ns).Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{})
	case "StatefulSet":
		_, err = s.cs.AppsV1().StatefulSets(ns).Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{})
	default:
		err = fmt.Errorf("unsupported workload kind %s", kind)
	}
	return err
}

// setReplicas retries on conflicts: the workload controllers keep updating
// the object status between the read and the write of the scale.
func (s *server) setReplicas(ctx context.Context, ns, kind, name string, replicas int32) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		switch kind {
		case "Deployment":
			sc, err := s.cs.AppsV1().Deployments(ns).GetScale(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			sc.Spec.Replicas = replicas
			_, err = s.cs.AppsV1().Deployments(ns).UpdateScale(ctx, name, sc, metav1.UpdateOptions{})
			return err
		case "StatefulSet":
			sc, err := s.cs.AppsV1().StatefulSets(ns).GetScale(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			sc.Spec.Replicas = replicas
			_, err = s.cs.AppsV1().StatefulSets(ns).UpdateScale(ctx, name, sc, metav1.UpdateOptions{})
			return err
		}
		return fmt.Errorf("unsupported workload kind %s", kind)
	})
}

// scaleDown records the replica count on the workload before scaling it to
// zero, so that a restart of this app can still scale it back.
func (s *server) scaleDown(ctx context.Context, ns string, w *workloadRef) error {
	if err := s.patchWorkloadMeta(ctx, ns, w.Kind, w.Name, &w.Replicas); err != nil {
		return err
	}
	if err := s.setReplicas(ctx, ns, w.Kind, w.Name, 0); err != nil {
		if uerr := s.patchWorkloadMeta(context.Background(), ns, w.Kind, w.Name, nil); uerr != nil {
			log.Printf("removing the scale-down marker of %s %s/%s: %v", w.Kind, ns, w.Name, uerr)
		}
		return err
	}
	return nil
}

func (s *server) scaleBack(ctx context.Context, ns, kind, name string, replicas int32) error {
	if err := s.setReplicas(ctx, ns, kind, name, replicas); err != nil {
		return err
	}
	return s.patchWorkloadMeta(ctx, ns, kind, name, nil)
}

func (s *server) restoreScaledWorkloads(ctx context.Context) {
	sel := metav1.ListOptions{LabelSelector: scaledLabel + "=" + s.cfg.instance}
	type item struct {
		kind, ns, name, replicas string
	}
	items := []item{}
	if list, err := s.cs.AppsV1().Deployments("").List(ctx, sel); err == nil {
		for _, d := range list.Items {
			items = append(items, item{"Deployment", d.Namespace, d.Name, d.Annotations[replicasAnnotation]})
		}
	} else {
		log.Printf("cleanup: listing deployments: %v", err)
	}
	if list, err := s.cs.AppsV1().StatefulSets("").List(ctx, sel); err == nil {
		for _, d := range list.Items {
			items = append(items, item{"StatefulSet", d.Namespace, d.Name, d.Annotations[replicasAnnotation]})
		}
	} else {
		log.Printf("cleanup: listing statefulsets: %v", err)
	}
	for _, it := range items {
		n, err := strconv.Atoi(it.replicas)
		if err != nil {
			log.Printf("cleanup: %s %s/%s has no valid replica count, left as is", it.kind, it.ns, it.name)
			continue
		}
		log.Printf("cleanup: scaling %s %s/%s back to %d replica(s)", it.kind, it.ns, it.name, n)
		if err := s.scaleBack(ctx, it.ns, it.kind, it.name, int32(n)); err != nil {
			log.Printf("cleanup: %v", err)
		}
	}
}

func (s *server) waitPVCReleased(ctx context.Context, ns, pvc string) error {
	deadline := time.Now().Add(podWaitTimeout)
	for {
		pods, err := s.podsUsingPVC(ctx, ns, pvc)
		if err != nil {
			return err
		}
		if len(pods) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("pod %s still uses PVC %s after %s", pods[0].Name, pvc, podWaitTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// startHelperPod runs this app's own image (it ships tar) with the PVC
// mounted at /data. It runs as root to restore the original owners.
func (s *server) startHelperPod(ctx context.Context, ns, pvc string) (string, error) {
	root, no, grace := int64(0), false, int64(1)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "frs-ui-restore-",
			Namespace:    ns,
			Labels:       map[string]string{managedByLabel: managedByValue, instanceLabel: s.cfg.instance},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  &no,
			TerminationGracePeriodSeconds: &grace,
			Containers: []corev1.Container{{
				Name:            "restore",
				Image:           s.cfg.helperImage,
				Command:         []string{"sleep", "21600"},
				SecurityContext: &corev1.SecurityContext{RunAsUser: &root, RunAsNonRoot: &no},
				VolumeMounts:    []corev1.VolumeMount{{Name: "data", MountPath: helperMountPath}},
			}},
			Volumes: []corev1.Volume{{
				Name:         "data",
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc}},
			}},
		},
	}
	created, err := s.cs.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("temporary pod: %w", err)
	}
	deadline := time.Now().Add(podWaitTimeout)
	for {
		p, err := s.cs.CoreV1().Pods(ns).Get(ctx, created.Name, metav1.GetOptions{})
		if err == nil {
			if p.Status.Phase == corev1.PodRunning {
				return p.Name, nil
			}
			reason := ""
			for _, cs := range p.Status.ContainerStatuses {
				if w := cs.State.Waiting; w != nil && w.Reason != "ContainerCreating" {
					reason = w.Reason + ": " + w.Message
				}
			}
			if p.Status.Phase == corev1.PodFailed || strings.Contains(reason, "ErrImagePull") || strings.Contains(reason, "ImagePullBackOff") || strings.Contains(reason, "CreateContainerConfigError") {
				s.deleteHelperPod(context.Background(), ns, p.Name)
				return "", fmt.Errorf("temporary pod %s did not start: %s", p.Name, reason)
			}
			if time.Now().After(deadline) {
				s.deleteHelperPod(context.Background(), ns, p.Name)
				return "", fmt.Errorf("temporary pod %s not running after %s (%s), check the events of the namespace", p.Name, podWaitTimeout, p.Status.Phase)
			}
		}
		select {
		case <-ctx.Done():
			s.deleteHelperPod(context.Background(), ns, created.Name)
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// deleteHelperPod deletes the pod and waits until it is gone, so that the
// volume is released before the workload is scaled back up.
func (s *server) deleteHelperPod(ctx context.Context, ns, name string) {
	if err := s.cs.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		log.Printf("deleting temporary pod %s/%s: %v", ns, name, err)
		return
	}
	for ctx.Err() == nil {
		if _, err := s.cs.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func (s *server) cleanupHelperPods(ctx context.Context, selector string) {
	pods, err := s.cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		log.Printf("cleanup: listing temporary pods: %v", err)
		return
	}
	for _, p := range pods.Items {
		log.Printf("cleanup: deleting orphan temporary pod %s/%s", p.Namespace, p.Name)
		s.deleteHelperPod(ctx, p.Namespace, p.Name)
	}
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
