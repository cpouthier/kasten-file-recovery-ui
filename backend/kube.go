package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport/spdy"
)

func shouldFallback(err error) bool {
	return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
}

// forwarder is a port-forward through the API server to the SFTP pod of a
// File Recovery Session. Veeam Kasten protects that pod with a NetworkPolicy
// that only admits the application namespace, the API server tunnel is the
// only way in from the namespace of this app.
type forwarder struct {
	port     int
	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

func (f *forwarder) alive() bool {
	select {
	case <-f.done:
		return false
	default:
		return true
	}
}

func (f *forwarder) close() { f.stopOnce.Do(func() { close(f.stop) }) }

func (s *server) forwardToService(ctx context.Context, ns, name string, port int) (*forwarder, error) {
	svc, err := s.cs.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("SFTP service: %w", err)
	}
	pods, err := s.cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(svc.Spec.Selector).String()})
	if err != nil {
		return nil, fmt.Errorf("SFTP pod: %w", err)
	}
	var pod *corev1.Pod
	for i := range pods.Items {
		if pods.Items[i].Status.Phase == corev1.PodRunning && pods.Items[i].DeletionTimestamp == nil {
			pod = &pods.Items[i]
			break
		}
	}
	if pod == nil {
		return nil, fmt.Errorf("no running SFTP pod behind service %s/%s", ns, name)
	}
	target := port
	for _, p := range svc.Spec.Ports {
		if int(p.Port) != port {
			continue
		}
		switch {
		case p.TargetPort.Type == intstr.Int && p.TargetPort.IntVal != 0:
			target = int(p.TargetPort.IntVal)
		case p.TargetPort.Type == intstr.String:
			for _, c := range pod.Spec.Containers {
				for _, cp := range c.Ports {
					if cp.Name == p.TargetPort.StrVal {
						target = int(cp.ContainerPort)
					}
				}
			}
		}
	}
	return s.forwardToPod(ns, pod.Name, target)
}

func (s *server) forwardToPod(ns, pod string, port int) (*forwarder, error) {
	url := s.cs.CoreV1().RESTClient().Post().Resource("pods").Namespace(ns).Name(pod).SubResource("portforward").URL()
	transport, upgrader, err := spdy.RoundTripperFor(s.rest)
	if err != nil {
		return nil, err
	}
	var dialer httpstream.Dialer = spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url)
	if ws, err := portforward.NewSPDYOverWebsocketDialer(url, s.rest); err == nil {
		dialer = portforward.NewFallbackDialer(ws, dialer, shouldFallback)
	}
	f := &forwarder{stop: make(chan struct{}), done: make(chan struct{})}
	ready := make(chan struct{})
	pf, err := portforward.NewOnAddresses(dialer, []string{"127.0.0.1"}, []string{fmt.Sprintf("0:%d", port)}, f.stop, ready, io.Discard, io.Discard)
	if err != nil {
		return nil, err
	}
	errc := make(chan error, 1)
	go func() {
		errc <- pf.ForwardPorts()
		close(f.done)
	}()
	select {
	case <-ready:
	case err := <-errc:
		return nil, fmt.Errorf("port-forward to %s/%s: %w", ns, pod, err)
	case <-time.After(30 * time.Second):
		f.close()
		return nil, fmt.Errorf("port-forward to %s/%s: timeout", ns, pod)
	}
	ports, err := pf.GetPorts()
	if err != nil || len(ports) == 0 {
		f.close()
		return nil, fmt.Errorf("port-forward to %s/%s: no local port", ns, pod)
	}
	f.port = int(ports[0].Local)
	return f, nil
}

// execStream runs cmd in a container with stdin attached and returns its
// stderr when it fails.
func (s *server) execStream(ctx context.Context, ns, pod, container string, cmd []string, stdin io.Reader) error {
	req := s.cs.CoreV1().RESTClient().Post().Resource("pods").Namespace(ns).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   cmd,
			Stdin:     stdin != nil,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(s.rest, http.MethodPost, req.URL())
	if err != nil {
		return err
	}
	if ws, err := remotecommand.NewWebSocketExecutor(s.rest, http.MethodGet, req.URL().String()); err == nil {
		if fb, err := remotecommand.NewFallbackExecutor(ws, exec, shouldFallback); err == nil {
			exec = fb
		}
	}
	var stdout, stderr strings.Builder
	err = exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: &limitedWriter{w: &stdout, n: 4096}, Stderr: &limitedWriter{w: &stderr, n: 8192}})
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return errors.New(err.Error() + ": " + msg)
		}
		return err
	}
	return nil
}

// limitedWriter keeps the first n bytes and silently drops the rest.
type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		k := min(len(p), l.n)
		_, _ = l.w.Write(p[:k])
		l.n -= k
	}
	return len(p), nil
}
