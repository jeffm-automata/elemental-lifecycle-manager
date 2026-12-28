{{/*
Expands the name of the chart.
*/}}
{{- define "elemental-lifecycle-manager.name" -}}
{{- default "elemental-lifecycle-manager" .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Expands the fully qualified application name.
*/}}
{{- define "elemental-lifecycle-manager.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := include "elemental-lifecycle-manager.name" . -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Expands the name of the controller's service account.
*/}}
{{- define "elemental-lifecycle-manager.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "elemental-lifecycle-manager.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/*
Expands the name of the controller's webhook service.
*/}}
{{- define "elemental-lifecycle-manager.webhookServiceName" -}}
{{- default (printf "%s-webhook-service" (include "elemental-lifecycle-manager.fullname" .)) .Values.webhook.service.name -}}
{{- end -}}

{{/*
Expands the name of the controller's metrics service.
*/}}
{{- define "elemental-lifecycle-manager.metricsServiceName" -}}
{{- default (printf "%s-metrics-service" (include "elemental-lifecycle-manager.fullname" .)) .Values.metrics.service.name -}}
{{- end -}}

{{/*
Expands the name of the ClusterRole that allows clients to read secure metrics.
*/}}
{{- define "elemental-lifecycle-manager.metricsReaderRoleName" -}}
{{- printf "%s-metrics-reader" (include "elemental-lifecycle-manager.fullname" .) -}}
{{- end -}}

{{/*
Expands the name of the controller's manager ClusterRole.
*/}}
{{- define "elemental-lifecycle-manager.managerRoleName" -}}
{{- printf "%s-manager-role" (include "elemental-lifecycle-manager.fullname" .) -}}
{{- end -}}

{{/*
Expands the name of the controller's manager ClusterRoleBinding.
*/}}
{{- define "elemental-lifecycle-manager.managerRoleBindingName" -}}
{{- printf "%s-manager-rolebinding" (include "elemental-lifecycle-manager.fullname" .) -}}
{{- end -}}

{{/*
Returns true when leader election should be enabled for the controller.
*/}}
{{- define "elemental-lifecycle-manager.leaderElectionEnabled" -}}
{{- $enabled := (.Values.leaderElection).enabled -}}
{{- if and (gt (int .Values.replicaCount) 1) (not (kindIs "invalid" $enabled)) (not $enabled) -}}
{{- fail "leaderElection.enabled=false needs replicaCount=1: two replicas without leader election would both run the controllers" -}}
{{- end -}}
{{- if or (gt (int .Values.replicaCount) 1) (kindIs "invalid" $enabled) $enabled -}}
true
{{- end -}}
{{- end -}}

{{/*
Returns true when the chart creates a PodDisruptionBudget: podDisruptionBudget.enabled, or, when that is empty (null),
whenever more than one replica runs. A budget that leaves no replica to evict would block every drain of the node
the only replica runs on, so it is refused.
*/}}
{{- define "elemental-lifecycle-manager.pdbEnabled" -}}
{{- $pdb := .Values.podDisruptionBudget | default dict -}}
{{- $enabled := $pdb.enabled -}}
{{- if kindIs "invalid" $enabled -}}
{{- $enabled = gt (int .Values.replicaCount) 1 -}}
{{- end -}}
{{- if $enabled -}}
{{- $min := $pdb.minAvailable | default 1 -}}
{{- if and (not (kindIs "string" $min)) (ge (int $min) (int .Values.replicaCount)) -}}
{{- fail (printf "podDisruptionBudget.minAvailable=%v needs replicaCount above it (replicaCount=%v): no replica could ever be evicted and the drain of its node would never end" $min .Values.replicaCount) -}}
{{- end -}}
true
{{- end -}}
{{- end -}}

{{/*
The affinity of the pods: .Values.affinity when it is set; otherwise, with more than one replica and podAntiAffinity
"soft", a preferred (not required) anti-affinity over the nodes, so that the replicas run on different nodes where
there are several and still all start on a cluster of one node.
*/}}
{{- define "elemental-lifecycle-manager.affinity" -}}
{{- if .Values.affinity -}}
{{- toYaml .Values.affinity -}}
{{- else if and (gt (int .Values.replicaCount) 1) (eq (toString (.Values.podAntiAffinity | default "soft")) "soft") -}}
podAntiAffinity:
  preferredDuringSchedulingIgnoredDuringExecution:
    - weight: 100
      podAffinityTerm:
        topologyKey: kubernetes.io/hostname
        labelSelector:
          matchLabels:
            {{- include "elemental-lifecycle-manager.selectorLabels" . | nindent 12 }}
{{- end -}}
{{- end -}}

{{/*
Expands the name of the RBAC role related to leader election.
*/}}
{{- define "elemental-lifecycle-manager.leaderRoleName" -}}
{{- printf "%s-leader-role" (include "elemental-lifecycle-manager.fullname" .) -}}
{{- end -}}

{{/*
Expands the name of the RBAC role binding related to leader election.
*/}}
{{- define "elemental-lifecycle-manager.leaderRoleBindingName" -}}
{{- printf "%s-leader-rolebinding" (include "elemental-lifecycle-manager.fullname" .) -}}
{{- end -}}

{{/*
Returns true when the chart should create and use the default cert-manager
webhook certificate instead of an existing user-provided secret.
*/}}
{{- define "elemental-lifecycle-manager.useDefaultWebhookCert" -}}
{{- if and .Values.webhook.enabled .Values.webhook.cert.createDefault -}}
{{- if .Values.webhook.cert.existingSecret -}}
{{- fail "webhook.cert.existingSecret must be empty when webhook.cert.createDefault=true" -}}
{{- end -}}
{{- if .Values.webhook.cert.caBundle -}}
{{- fail "webhook.cert.caBundle must be empty when webhook.cert.createDefault=true" -}}
{{- end -}}
true
{{- end -}}
{{- end -}}

{{/*
Returns true when secure metrics should use a chart-created cert-manager
certificate instead of an existing user-provided secret.
*/}}
{{- define "elemental-lifecycle-manager.useDefaultMetricsCert" -}}
{{- if and .Values.metrics.enabled .Values.metrics.secure .Values.metrics.cert.createDefault -}}
{{- if .Values.metrics.cert.existingSecret -}}
{{- fail "metrics.cert.existingSecret must be empty when metrics.cert.createDefault=true" -}}
{{- end -}}
true
{{- end -}}
{{- end -}}

{{/*
Expands the name of the cert-manager Certificate for the webhook server.
*/}}
{{- define "elemental-lifecycle-manager.webhookCertificateName" -}}
{{- printf "%s-serving-cert" (include "elemental-lifecycle-manager.fullname" .) -}}
{{- end -}}

{{/*
Expands the name of the Secret containing the webhook serving certificate.
*/}}
{{- define "elemental-lifecycle-manager.webhookCertificateSecretName" -}}
{{- printf "%s-webhook-server-cert" (include "elemental-lifecycle-manager.fullname" .) -}}
{{- end -}}

{{/*
Expands the name of the self-signed cert-manager Issuer.
*/}}
{{- define "elemental-lifecycle-manager.certificateIssuerName" -}}
{{- printf "%s-selfsigned-issuer" (include "elemental-lifecycle-manager.fullname" .) -}}
{{- end -}}

{{/*
Expands the name of the cert-manager Certificate for the metrics server.
*/}}
{{- define "elemental-lifecycle-manager.metricsCertificateName" -}}
{{- printf "%s-metrics-certs" (include "elemental-lifecycle-manager.fullname" .) -}}
{{- end -}}

{{/*
Expands the name of the Secret containing the metrics serving certificate.
*/}}
{{- define "elemental-lifecycle-manager.metricsCertificateSecretName" -}}
{{- printf "%s-metrics-server-cert" (include "elemental-lifecycle-manager.fullname" .) -}}
{{- end -}}

{{/*
Expands the metrics certificate Secret name, requires an existing secret when
metrics.cert.createDefault is false.
*/}}
{{- define "elemental-lifecycle-manager.metricsSecretName" -}}
{{- if include "elemental-lifecycle-manager.useDefaultMetricsCert" . -}}
{{- include "elemental-lifecycle-manager.metricsCertificateSecretName" . -}}
{{- else -}}
{{- required "metrics.cert.existingSecret is required when metrics.cert.createDefault=false" .Values.metrics.cert.existingSecret -}}
{{- end -}}
{{- end -}}

{{/*
Expands the webhook certificate Secret name, requires an existing secret when
webhook.cert.createDefault is false.
*/}}
{{- define "elemental-lifecycle-manager.webhookSecretName" -}}
{{- if include "elemental-lifecycle-manager.useDefaultWebhookCert" . -}}
{{- include "elemental-lifecycle-manager.webhookCertificateSecretName" . -}}
{{- else -}}
{{- required "webhook.cert.existingSecret is required when webhook.cert.createDefault=false" .Values.webhook.cert.existingSecret -}}
{{- end -}}
{{- end -}}

{{/*
Renders common labels shared by all chart resources.
*/}}
{{- define "elemental-lifecycle-manager.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | quote }}
app.kubernetes.io/name: {{ include "elemental-lifecycle-manager.name" . | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
app.kubernetes.io/part-of: elemental-lifecycle-manager
{{- end -}}

{{/*
Renders selector labels shared by the Deployment pod template and Services.
*/}}
{{- define "elemental-lifecycle-manager.selectorLabels" -}}
app.kubernetes.io/name: {{ include "elemental-lifecycle-manager.name" . | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end -}}

{{/*
C60: the volumes with the cluster's registry setting (RKE2 registries.yaml) that the Lifecycle Manager reads for what it
fetches itself (release manifest, pre-flight reads, charts). With registries.secretName: that Secret (key
registries.yaml). Else with registries.fromNode: the nodes' directory /etc/rancher/rke2, read-only and only by the init
container, which copies registries.yaml (root's, mode 0600 on the node) into a memory volume for the Lifecycle
Manager's user. Empty when neither.
*/}}
{{- define "elemental-lifecycle-manager.registriesVolume" -}}
{{- $r := .Values.registries | default dict -}}
{{- if $r.secretName -}}
- name: registries
  secret:
    secretName: {{ $r.secretName }}
    items:
      - key: registries.yaml
        path: registries.yaml
{{- else if $r.fromNode -}}
- name: registries
  emptyDir:
    medium: Memory
    sizeLimit: 1Mi
- name: registries-node
  hostPath:
    path: {{ $r.nodeDirectory | default "/etc/rancher/rke2" }}
    type: Directory
{{- end -}}
{{- end -}}

{{/*
C60: the init container that copies the nodes' registries.yaml for the Lifecycle Manager (registries.fromNode).
*/}}
{{- define "elemental-lifecycle-manager.registriesInit" -}}
{{- $r := .Values.registries | default dict -}}
{{- if and $r.fromNode (not $r.secretName) -}}
- name: registries
  image: "{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}"
  imagePullPolicy: {{ .Values.image.pullPolicy }}
  args: ["copy-registries", "/host-rke2/registries.yaml", "/etc/elemental/registries/registries.yaml", "65532", "65532"]
  securityContext:
    runAsUser: 0
    runAsNonRoot: false
    readOnlyRootFilesystem: true
    allowPrivilegeEscalation: false
    capabilities:
      drop:
        - ALL
      add:
        - CHOWN
  volumeMounts:
    - mountPath: /host-rke2
      name: registries-node
      readOnly: true
    - mountPath: /etc/elemental/registries
      name: registries
{{- end -}}
{{- end -}}
