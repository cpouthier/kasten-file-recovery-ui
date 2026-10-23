package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	pollStarting   = 3 * time.Second
	pollReady      = 10 * time.Second
	startTimeout   = 15 * time.Minute
	keepEndedFor   = 10 * time.Minute
	cleanupTimeout = 30 * time.Second
)

var errNotReady = errors.New("the session is not ready")

// session is one FileRecoverySession created from the UI, with the SSH key
// that opens it. The private key only lives in memory.
type session struct {
	ID               string
	Namespace        string
	RestorePoint     string
	RestorePointTime time.Time
	PVC              string
	FRS              string
	User             string
	Created          time.Time

	mu         sync.Mutex
	state      string
	message    string
	conditions []condition
	expiry     time.Time
	transport  *sftpTransport
	signer     ssh.Signer
	pf         *forwarder
	sshc       *ssh.Client
	sftpc      *sftp.Client
	job        *restoreJob
	stopWatch  context.CancelFunc
	ended      bool
}

type sessionView struct {
	ID               string      `json:"id"`
	Namespace        string      `json:"namespace"`
	RestorePoint     string      `json:"restorePoint"`
	RestorePointTime time.Time   `json:"restorePointTime"`
	PVC              string      `json:"pvc"`
	FRS              string      `json:"frs"`
	User             string      `json:"user"`
	Created          time.Time   `json:"created"`
	State            string      `json:"state"`
	Message          string      `json:"message,omitempty"`
	Conditions       []condition `json:"conditions"`
	Expiry           *time.Time  `json:"expiry,omitempty"`
	Fingerprint      string      `json:"hostKeyFingerprint,omitempty"`
	Job              *jobView    `json:"job,omitempty"`
}

func (sess *session) view() sessionView {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	v := sessionView{
		ID: sess.ID, Namespace: sess.Namespace, RestorePoint: sess.RestorePoint, RestorePointTime: sess.RestorePointTime,
		PVC: sess.PVC, FRS: sess.FRS, User: sess.User, Created: sess.Created,
		State: sess.state, Message: sess.message, Conditions: sess.conditions,
	}
	if v.Conditions == nil {
		v.Conditions = []condition{}
	}
	if !sess.expiry.IsZero() {
		e := sess.expiry
		v.Expiry = &e
	}
	if sess.transport != nil {
		v.Fingerprint = sess.transport.Fingerprint
	}
	if sess.job != nil {
		jv := sess.job.view()
		v.Job = &jv
	}
	return v
}

// disconnectLocked closes the SFTP client, the SSH connection and the
// port-forward. sess.mu must be held.
func (sess *session) disconnectLocked() {
	if sess.sftpc != nil {
		_ = sess.sftpc.Close()
	}
	if sess.sshc != nil {
		_ = sess.sshc.Close()
	}
	if sess.pf != nil {
		sess.pf.close()
	}
	sess.sftpc, sess.sshc, sess.pf = nil, nil, nil
}

func (sess *session) jobRunning() bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.job != nil && sess.job.running()
}

type sessionStore struct {
	mu sync.Mutex
	m  map[string]*session
}

func newSessionStore() *sessionStore { return &sessionStore{m: map[string]*session{}} }

func (st *sessionStore) add(s *session) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.m[s.ID] = s
}

func (st *sessionStore) get(id string) *session {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.m[id]
}

func (st *sessionStore) remove(id string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.m, id)
}

func (st *sessionStore) count() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.m)
}

func (st *sessionStore) all() []*session {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]*session, 0, len(st.m))
	for _, s := range st.m {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

func randomID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// createSession generates a throwaway SSH key pair, creates the
// FileRecoverySession with its public half and starts watching it.
func (s *server) createSession(ctx context.Context, user string, rp *restorePoint, pvc string) (*session, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, err
	}
	pub := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " kasten-file-recovery-ui"
	name, err := s.createFRS(ctx, rp.Namespace, rp.Name, pvc, pub, user)
	if err != nil {
		return nil, err
	}
	sess := &session{
		ID: randomID(), Namespace: rp.Namespace, RestorePoint: rp.Name, RestorePointTime: rp.Time,
		PVC: pvc, FRS: name, User: user, Created: time.Now(),
		state: "Starting", signer: signer,
	}
	wctx, cancel := context.WithCancel(context.Background())
	sess.stopWatch = cancel
	s.sessions.add(sess)
	log.Printf("session %s: created FileRecoverySession %s/%s (restore point %s, PVC %s) for %s", sess.ID, rp.Namespace, name, rp.Name, pvc, user)
	go s.watchSession(wctx, sess)
	return sess, nil
}

func (s *server) watchSession(ctx context.Context, sess *session) {
	interval := pollStarting
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		u, err := s.dyn.Resource(frsGVR).Namespace(sess.Namespace).Get(ctx, sess.FRS, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				s.endSession(sess, "Failed", "The FileRecoverySession was deleted outside of this UI.")
				return
			}
			if ctx.Err() == nil {
				log.Printf("session %s: reading FileRecoverySession: %v", sess.ID, err)
			}
			continue
		}
		st := readFRSStatus(u)
		sess.mu.Lock()
		wasReady := sess.state == "Ready"
		sess.conditions, sess.expiry = st.Conditions, st.Expiry
		if st.State != "Failed" {
			sess.state = st.State
		}
		if st.State == "Ready" {
			sess.transport = st.Transport
		}
		sess.mu.Unlock()

		switch {
		case st.State == "Failed" && wasReady:
			s.endSession(sess, "Expired", "The session reached its maximum duration and was closed.")
			return
		case st.State == "Failed":
			s.endSession(sess, "Failed", st.failureMessage())
			return
		case st.State == "Ready" && !st.Expiry.IsZero() && time.Now().After(st.Expiry):
			s.endSession(sess, "Expired", "The session reached its maximum duration and was closed.")
			return
		case st.State != "Ready" && time.Since(sess.Created) > startTimeout:
			s.endSession(sess, "Failed", fmt.Sprintf("The session was not ready after %s.", startTimeout))
			return
		}
		if st.State == "Ready" {
			interval = pollReady
		}
	}
}

// endSession disconnects, deletes the FileRecoverySession and keeps the
// session visible a few minutes so that the UI can show why it ended.
func (s *server) endSession(sess *session, state, message string) {
	sess.mu.Lock()
	if sess.ended {
		sess.mu.Unlock()
		return
	}
	sess.ended = true
	sess.state, sess.message = state, message
	sess.disconnectLocked()
	if sess.stopWatch != nil {
		sess.stopWatch()
	}
	sess.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if err := s.deleteFRS(ctx, sess.Namespace, sess.FRS); err != nil {
		log.Printf("session %s: deleting FileRecoverySession %s/%s: %v", sess.ID, sess.Namespace, sess.FRS, err)
	}
	log.Printf("session %s: %s %s", sess.ID, strings.ToLower(state), message)
	time.AfterFunc(keepEndedFor, func() { s.sessions.remove(sess.ID) })
}

func (s *server) closeSession(sess *session) {
	s.endSession(sess, "Closed", "Closed by "+sess.User+".")
	s.sessions.remove(sess.ID)
}

func (s *server) closeAllSessions(ctx context.Context) {
	var wg sync.WaitGroup
	for _, sess := range s.sessions.all() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.endSession(sess, "Closed", "The server stopped.")
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// sftpClient returns a connected SFTP client, reconnecting the port-forward
// and the SSH connection when they dropped.
func (s *server) sftpClient(ctx context.Context, sess *session) (*sftp.Client, error) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.state != "Ready" || sess.transport == nil {
		return nil, errNotReady
	}
	if sess.sftpc != nil && sess.pf != nil && sess.pf.alive() {
		return sess.sftpc, nil
	}
	sess.disconnectLocked()
	tr := sess.transport
	_, _, hostKey, _, _, err := ssh.ParseKnownHosts([]byte(tr.HostKey))
	if err != nil {
		return nil, fmt.Errorf("host key of the SFTP service: %w", err)
	}
	pf, err := s.forwardToService(ctx, tr.ServiceNamespace, tr.Service, tr.Port)
	if err != nil {
		return nil, err
	}
	conn, err := ssh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", pf.port), &ssh.ClientConfig{
		User:            "root",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(sess.signer)},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
		Timeout:         20 * time.Second,
	})
	if err != nil {
		pf.close()
		return nil, fmt.Errorf("SSH connection to the SFTP service: %w", err)
	}
	client, err := sftp.NewClient(conn, sftp.UseConcurrentReads(true), sftp.MaxConcurrentRequestsPerFile(32))
	if err != nil {
		_ = conn.Close()
		pf.close()
		return nil, fmt.Errorf("SFTP subsystem: %w", err)
	}
	sess.pf, sess.sshc, sess.sftpc = pf, conn, client
	go func() {
		_ = conn.Wait()
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if sess.sshc == conn {
			sess.disconnectLocked()
		}
	}()
	return client, nil
}

// cleanupOrphans removes what a previous run of this instance left behind.
func (s *server) cleanupOrphans(ctx context.Context) {
	sel := instanceLabel + "=" + s.cfg.instance
	if list, err := s.dyn.Resource(frsGVR).Namespace("").List(ctx, metav1.ListOptions{LabelSelector: sel}); err != nil {
		log.Printf("cleanup: listing FileRecoverySessions: %v", err)
	} else {
		for _, u := range list.Items {
			log.Printf("cleanup: deleting orphan FileRecoverySession %s/%s", u.GetNamespace(), u.GetName())
			if err := s.deleteFRS(ctx, u.GetNamespace(), u.GetName()); err != nil {
				log.Printf("cleanup: %v", err)
			}
		}
	}
	s.cleanupHelperPods(ctx, sel)
	s.restoreScaledWorkloads(ctx)
}
