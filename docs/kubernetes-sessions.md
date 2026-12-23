# Kubernetes session Jobs

Set `sandbox.engine = "kube"` to launch each session as a Job in the
namespace of the hive-lite controller. Podman remains the default. The
controller and Jobs must share the namespace; the controller's data directory
must be on the configured PVC so each Job can mount its worktree by `subPath`.
For example:

```toml
[sandbox]
engine = "kube"
cpus = 2
memory_mb = 4096

[sandbox.kube]
claim = "hive-lite-state"
node = "worker-1" # optional; use when the PVC is node-local
tolerate = ["example.org/slow-link"] # optional; taint keys the session pods accept
service_account = "hive-lite-session" # optional
priority_class = "hive-lite-session" # optional; must exist in the cluster
```

The configured CPU and memory values become resource limits (`2` CPU and
`4096Mi` in this example); each session requests `500m` and `1Gi`, so size
the namespace quota for both. Jobs use the `priority_class` if one is set
(a missing class makes the cluster refuse every session), keep finished results for 10 minutes, and mount the workspace
PVC at the same path used by the controller. The pod template explicitly sets
`automountServiceAccountToken: false`; the session does not receive a
Kubernetes API token. The optional `service_account` selects the workload
identity only; it is not the controller identity and does not need an RBAC
Role.

Triage of undisclosed security advisories (`[advisories]`) is not available on
this engine: a pod's log can be read and shipped by others, and its network is
the cluster's. hive-lite refuses to start with both set.

## Controller RBAC

Bind a namespace-scoped Role to the ServiceAccount used by the controller
pod. Replace `hive-lite-controller` if the controller runs under a
differently named ServiceAccount. The controller needs no cluster-scoped
permissions and no access to Secret contents:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: hive-lite-sessions
  namespace: hive-lite
rules:
  - apiGroups: ["batch"]
    resources: ["jobs"]
    verbs: ["create", "get", "list", "delete"]
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get", "list"]
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["get", "list"]
  - apiGroups: [""]
    resources: ["serviceaccounts"]
    verbs: ["get"]
  - apiGroups: ["networking.k8s.io"]
    resources: ["networkpolicies"]
    verbs: ["delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: hive-lite-sessions
  namespace: hive-lite
subjects:
  - kind: ServiceAccount
    name: hive-lite-controller
    namespace: hive-lite
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: hive-lite-sessions
```

The `serviceaccounts/get` permission lets the launcher read configured
image-pull-secret *names*; it does not read Secret data. The reaper lists
managed Jobs and deletes orphaned Jobs, and best-effort deletes a same-named
NetworkPolicy. It deliberately leaves finished Jobs to their TTL. The
controller's ServiceAccount token is used only by the controller; the Job's
pod template disables token automount.

## Reading Pipelines-as-Code logs

When a failed Pipelines-as-Code check's text shows no error, the controller
reads the failed pods' logs through the Kubernetes API with its own
ServiceAccount. That needs a read-only Role in the namespace the
PipelineRuns run in (here `pac-tuna-os`):

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: hive-lite-pac-logs
  namespace: pac-tuna-os
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["list"]
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: hive-lite-pac-logs
  namespace: pac-tuna-os
subjects:
  - kind: ServiceAccount
    name: hive-lite-controller
    namespace: hive-lite
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: hive-lite-pac-logs
```

Without it the agents see only the check's text, and the controller logs
`cluster log not fully read` with the API's answer, once per check.

## Job template

The launcher creates one Job per session. This abbreviated example shows the
resource, priority, token, TTL, and state-PVC fields; names, labels,
subPaths, and resource values are generated from each run and the config:

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  namespace: hive-lite
  labels:
    app.kubernetes.io/managed-by: hive-kubejob
spec:
  backoffLimit: 0
  ttlSecondsAfterFinished: 600
  template:
    spec:
      restartPolicy: Never
      priorityClassName: hive-lite-session
      serviceAccountName: hive-lite-session
      automountServiceAccountToken: false
      containers:
        - name: kick
          image: hive-lite-runner:latest
          resources:
            requests:
              cpu: 500m
              memory: 1Gi
            limits:
              cpu: "2"
              memory: 4096Mi
          volumeMounts:
            - name: workspace
              mountPath: /workspace
              subPath: work/<session>
      volumes:
        - name: workspace
          persistentVolumeClaim:
            claimName: hive-lite-state
```

Create the PriorityClass separately with the desired cluster
priority before enabling the kube engine. The configured PVC must be
attachable from any selected Job node (or constrain Jobs to its node).
