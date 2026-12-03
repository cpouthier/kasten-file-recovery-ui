# Kasten File Recovery UI

**v1.0.2**, a web interface for the Veeam Kasten **File Recovery Sessions** API. It lets an application owner browse the files of an exported restore point and bring back a single file or folder, without restoring the whole application.

Veeam Kasten exposes File Recovery Sessions only as a Kubernetes custom resource (`FileRecoverySession`, `datamover.kio.kasten.io/v1alpha1`) and an SFTP endpoint. The dashboard has no screen for it. This app drives that API from a browser: pick a namespace, a restore point and a volume, browse the files, then download them or write them back to the live PVC.

![Browsing an exported volume](doc/browser.png)

---

## What it does

| Area | Details |
|------|---------|
| **Catalog** | Namespaces that have exported restore points with volume data (`k10.kasten.io/exportType` other than `appConfigOnly`), newest restore point first, with the PVCs each one contains (size, StorageClass, volume mode) |
| **Recovery session** | Creates the `FileRecoverySession` with a throwaway SSH key generated in memory, follows its progress (validated, pod started, volume mounted, service created, ready) and shows the expiry countdown. Closing the session deletes the CR |
| **Browse** | File tree of the volume as it was at backup time, with size, modification date, owner (UID:GID), mode and symlink targets |
| **Download** | A single file, or a whole folder as a `.tar.gz` |
| **Restore** | Writes the selection back to the live PVC, either into a new `restored-<date>/` folder or over the original files, keeping owners, permissions, dates and symlinks |
| **Restore methods** | Through a running pod of the application (no downtime), or from a temporary pod after scaling the Deployment or StatefulSet down to zero (for images without `tar`, read-only mounts, or CSI drivers that refuse a second mount) |
| **Safety** | Paths cannot escape the volume, a restore through a container mounting a `subPath` is limited to that subPath, an overwrite needs an explicit confirmation, the Veeam Kasten namespace is never offered |
| **Crash recovery** | On start, the app deletes the sessions and temporary pods left by a previous run and scales back any workload it had scaled down |
| **Authentication** | None, or any OIDC provider (Keycloak, Entra ID, Dex, Okta...) through an oauth2-proxy sidecar, with each action checked against the Kubernetes RBAC of the user |

---

## How it works

```
 Browser ──► kasten-file-recovery-ui ──(1) create FileRecoverySession──► application namespace
                     │                                                         │
                     │                                          Veeam Kasten mounts the exported
                     │                                          volume read-only in an SFTP pod
                     │                                                         ▼
                     ├──(2) port-forward through the API server ──► SFTP pod (kasten-io)
                     │        SSH key generated per session, host key verified
                     │
                     └──(3) restore: tar stream ──► kubectl exec into the application pod
                                                    or into a temporary pod mounting the PVC
```

- **Why a port-forward.** Veeam Kasten protects every session with a NetworkPolicy that only lets the application namespace reach the SFTP pod (on top of the `default-deny` policy of `kasten-io`). The app runs in its own namespace, so it reaches the SFTP pod through the API server (`pods/portforward`), which NetworkPolicies do not filter.
- **Why two restore methods.** Some CSI drivers (OpenEBS ZFS LocalPV, for example) refuse to mount a ReadWriteOnce volume in a second pod, even on the same node. Writing through the pod that already mounts the volume works with any driver. When that is not possible, the app stops the workload, mounts the PVC in a temporary pod, writes the files and starts the workload again.
- **State.** Sessions and their SSH private keys only live in memory, the Deployment therefore runs a single replica with the `Recreate` strategy. Every object the app creates carries the label `kasten-file-recovery-ui/instance=<release namespace>.<release name>`.

---

## Requirements and limitations

- Veeam Kasten with File Recovery Session support (tested with 9.0.8).
- Restore points must be **exported** (to object storage, NFS/SMB or a Veeam repository). Local snapshots cannot be browsed.
- Volumes exported in Filesystem mode, or in Block mode with an unencrypted `ext4`, `xfs` or `ntfs` filesystem (Veeam Kasten limitation).
- A session lasts 30 minutes by default and Veeam Kasten limits the number of mounts per namespace (4) and per cluster (16). Change them with the Veeam Kasten Helm values `frs.sessionExpiryTimeInMinutes`, `frs.maxMountsPerNamespace` and `frs.maxSystemMounts`.
- **Through a running pod:** the container image must provide `tar`, and the volume must be mounted read-write.
- **Temporary pod:** the pods mounting the PVC must belong to a single Deployment or StatefulSet (bare pods and operator-managed pods are not scaled). The temporary pod runs as root to restore the original owners, the Pod Security level of the namespace must allow it (on OpenShift, the service account `default` of the namespace needs the `anyuid` SCC).
- A restore to the original location replaces the selected files, files that only exist in the live volume are kept. Applications that keep files open (databases) should be stopped first, or restored to a new folder.

---

## Deployment

### Prerequisites

- A Kubernetes cluster (any distribution: K3s, RKE2, OpenShift, EKS, AKS, GKE, vanilla...) with Veeam Kasten installed
- Helm 3
- `kubectl`, or `oc` on OpenShift

### Install with Helm

The repository is private, clone it first, then install the chart:

```bash
git clone https://github.com/cpouthier/kasten-file-recovery-ui.git
cd kasten-file-recovery-ui

helm install kasten-file-recovery-ui ./helm/kasten-file-recovery-ui \
  --namespace kasten-file-recovery-ui --create-namespace \
  --set clusterName=my-cluster
```

Then open the UI:

```bash
kubectl -n kasten-file-recovery-ui port-forward svc/kasten-file-recovery-ui 8080:80
# open http://localhost:8080
```

On OpenShift, use `oc` and expose it with a Route:

```bash
helm install kasten-file-recovery-ui ./helm/kasten-file-recovery-ui \
  --namespace kasten-file-recovery-ui --create-namespace \
  --set route.enabled=true \
  --set auth.mode=oidc ...   # see Authentication below
oc get route kasten-file-recovery-ui -n kasten-file-recovery-ui
```

To upgrade, `git pull` then `helm upgrade` with the same values. To remove it:

```bash
helm uninstall kasten-file-recovery-ui -n kasten-file-recovery-ui
kubectl delete namespace kasten-file-recovery-ui
```

### Main values

| Value | Default | Description |
|-------|---------|-------------|
| `clusterName` | `""` | Name shown in the header |
| `kastenNamespace` | `kasten-io` | Namespace of Veeam Kasten |
| `namespaces.include` | `""` | Regular expression, only matching namespaces are offered (empty: all) |
| `namespaces.exclude` | `^(kube-.*\|kasten-io)$` | Regular expression, matching namespaces are hidden |
| `restore.exec.enabled` | `true` | Allow restores through a running pod of the application (grants `pods/exec`) |
| `restore.helperPod.enabled` | `true` | Allow restores from a temporary pod with scale down (grants pod creation, `pods/exec` and scale) |
| `auth.mode` | `none` | `none` or `oidc` |
| `service.type` | `ClusterIP` | `ClusterIP`, `NodePort` or `LoadBalancer` |
| `ingress.enabled`, `ingress.host`, `ingress.tls.*` | `false` | Kubernetes Ingress |
| `route.enabled`, `route.host` | `false` | OpenShift Route |
| `image.repository`, `image.tag` | `docker.io/cpouthier/kasten-file-recovery-ui`, appVersion | Multi-arch image (amd64, arm64) |

With both restore methods disabled the UI is **download only** and the ClusterRole has no write access to pods or workloads.

### Authentication

**`auth.mode: none`** (default). There is no login, anyone who reaches the UI can browse and restore in the allowed namespaces. Keep the Service `ClusterIP` and use `kubectl port-forward` (which already requires access to the cluster), or protect the URL by other means. The Helm notes print a warning when the UI is exposed without authentication.

**`auth.mode: oidc`**. An oauth2-proxy sidecar handles the login with any OIDC provider, the app only listens on localhost behind it. Each action is then checked with a `SubjectAccessReview` against the permissions of the logged-in user, the same ones Veeam Kasten requires:

| Action | Kubernetes permission (in the application namespace) |
|--------|------------------------------------------------------|
| See the namespace and its restore points | `list restorepoints.apps.kio.kasten.io` |
| Open a session, browse, download | `create filerecoverysessions.datamover.kio.kasten.io` |
| Restore to the live PVC | `create restoreactions.actions.kio.kasten.io` |

The Veeam Kasten ClusterRoles `k10-basic` (bound per namespace with a RoleBinding) and `k10-admin` grant them, so existing Veeam Kasten RBAC applies unchanged. Users only see their own sessions.

Example with Keycloak. Create a confidential client with the callback `https://<host>/oauth2/callback` and a `groups` claim mapper (Group Membership, without the full path), then:

```bash
kubectl create namespace kasten-file-recovery-ui
kubectl -n kasten-file-recovery-ui create secret generic kfr-oidc \
  --from-literal=client-secret='<client secret>' \
  --from-literal=cookie-secret="$(openssl rand -base64 32 | head -c 32)"

helm upgrade --install kasten-file-recovery-ui ./helm/kasten-file-recovery-ui \
  -n kasten-file-recovery-ui \
  --set auth.mode=oidc \
  --set auth.oidc.issuerUrl=https://keycloak.example.com/realms/<realm> \
  --set auth.oidc.clientId=kasten-file-recovery-ui \
  --set auth.oidc.existingSecret=kfr-oidc \
  --set auth.oidc.redirectUrl=https://file-recovery.example.com/oauth2/callback \
  --set ingress.enabled=true --set ingress.host=file-recovery.example.com
```

The OIDC identity must map to the Kubernetes user and groups your RoleBindings use. Set the same claim and prefixes as the OIDC configuration of the API server or of Veeam Kasten:

| Value | Default | Description |
|-------|---------|-------------|
| `auth.oidc.usernameHeader` | `X-Forwarded-Email` | `X-Forwarded-Email`, `X-Forwarded-User` (subject) or `X-Forwarded-Preferred-Username` |
| `auth.oidc.usernamePrefix` | `""` | Prefix added to the user name, e.g. `oidc:` |
| `auth.oidc.groupsPrefix` | `""` | Prefix added to each group |
| `auth.oidc.groupsClaim` | `groups` | Claim holding the groups |
| `auth.oidc.allowedGroups` | `[]` | Only members of these groups can log in |

### Permissions of the app

The chart creates a ClusterRole and a Role in the Veeam Kasten namespace:

| Scope | Resources | Verbs | Why |
|-------|-----------|-------|-----|
| Cluster | `restorepoints`, `restorepoints/details` | get, list | Catalog and PVC list |
| Cluster | `filerecoverysessions` | get, list, create, delete | Sessions |
| Cluster | `persistentvolumeclaims`, `pods`, `replicasets`, `deployments`, `statefulsets` | get, list | Find which pods mount the PVC |
| Cluster | `pods/exec` | create | Restore (when a restore method is enabled) |
| Cluster | `pods` create/delete, `deployments`/`statefulsets` patch, `*/scale` update | | Temporary pod method only |
| Cluster | `subjectaccessreviews` | create | OIDC mode only |
| `kasten-io` | `services` get, `pods/portforward` create | | Reach the SFTP pod of the sessions |

---

## User guide

### 1. Pick a namespace and a restore point

The left column lists the namespaces that have exported restore points, with the number of restore points and the age of the latest export. Select one: its restore points appear newest first, with the policy and the location profile. Select a restore point to list the volumes it contains.

![Restore points and volumes](doc/restore-points.png)

### 2. Open a recovery session

Click **Browse files** on a volume. Veeam Kasten starts a recovery pod and mounts the exported volume read-only, which usually takes one to three minutes. The progress follows the conditions of the `FileRecoverySession`. Nothing changes in the application at this stage.

![Session starting](doc/session-starting.png)

Open sessions are listed at the top of the left column with their state and remaining time. A session ends when you click **Close session**, when it expires, or when the app stops.

### 3. Browse and download

Navigate with the folder names and the breadcrumb. Each row shows the size, modification date, owner and mode of the file as it was at backup time. The download button fetches a file, or a folder as a `.tar.gz`.

![Browsing an exported volume, dark theme](doc/browser-dark.png)

### 4. Restore to the live volume

Tick files and folders, then click **Restore**. Choose:

- **Destination**: a new `restored-<date>/` folder at the root of the mounted volume (safe, nothing is overwritten), or the **original location** (requires a confirmation).
- **Method**: one entry per container that mounts the volume (no downtime, needs `tar` in the image), or **Stop the application and use a temporary pod**. Methods that cannot handle the selection are greyed out with the reason (read-only mount, selection outside of the mounted subPath, PVC also used by unmanaged pods).

![Restore options](doc/restore-dialog.png)

The progress shows each step, the files and bytes written, and the final destination. With the temporary pod method the log also shows the scale down, the temporary pod and the scale back.

![Restore completed](doc/restore-done.png)

---

## Troubleshooting

| Symptom | Cause and fix |
|---------|---------------|
| A namespace is missing | It has no exported restore point with volume data, it matches `namespaces.exclude`, or (OIDC) the user cannot list its restore points |
| Session stays in `Processing` then fails | Look at the message, then at the `frs-*` pod in `kasten-io`. Check the session limits (`frs.maxMountsPerNamespace`) and that the volume filesystem is supported |
| `tar is not available in container` | Use the temporary pod method |
| `device already mounted` or the temporary pod stays pending | The CSI driver refuses a second mount, use the method through the running pod, or let the temporary pod method scale the workload down |
| Temporary pod rejected | The Pod Security level of the namespace forbids root pods, use the method through the running pod |
| Workload left at 0 replicas | Restart the app, it scales back every workload labelled `kasten-file-recovery-ui/scaled-down` with its own instance. The original count is in the annotation `kasten-file-recovery-ui/replicas` |

---

## Changelog

| Version | Changes |
|---------|---------|
| 1.0.2 | Security: Go dependencies golang.org/x/crypto 0.59.0 (GO-2026-5932) and golang.org/x/net 0.63.0 (GO-2026-6860, 6866), rebuilt with the latest Go 1.26 and Alpine 3.22 patches |
| 1.0.1 | Fixed: the temporary pod restore failed with "the object has been modified" when the Deployment or StatefulSet controller updated the workload while it was being scaled down, scaling now retries on conflicts. A failed scale down no longer leaves the `kasten-file-recovery-ui/scaled-down` label and replica annotation on the workload |
| 1.0.0 | First release: catalog of exported restore points and their PVCs, File Recovery Sessions with in-memory SSH keys and host key verification, SFTP through an API server port-forward, file browser, file and folder download, restore to a new folder or in place through a running pod (with subPath support) or a temporary pod with automatic scale down and back, crash recovery of sessions, temporary pods and scaled workloads, optional OIDC with per-action Kubernetes RBAC checks, light and dark themes, Helm chart with Ingress, OpenShift Route and per-method RBAC, multi-arch image |
