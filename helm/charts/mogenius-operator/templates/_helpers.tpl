{{/*
Name of the ServiceAccount used by the operator. Overridable via serviceAccount.name.
*/}}
{{- define "chart.serviceAccountName" -}}
{{- .Values.serviceAccount.name | default "mogenius-operator-service-account-app" -}}
{{- end }}

{{/*
Name of the PriorityClass the chart creates (priorityClass.name, or
"<fullnameOverride>-critical").
*/}}
{{- define "chart.priorityClass.name" -}}
{{- .Values.priorityClass.name | default (printf "%s-critical" .Values.fullnameOverride) -}}
{{- end }}

{{/*
Whether the chart-managed PriorityClass should be rendered: priorityClass.create
is true and at least one enabled workload has no priorityClassName override of
its own (otherwise nothing would reference the class).
*/}}
{{- define "chart.priorityClass.needed" -}}
{{- $v := .Values -}}
{{- if and $v.priorityClass.create (or (not $v.priorityClassName) (and $v.valkey.enabled (not $v.valkey.priorityClassName)) (and $v.nodeMetrics.enabled (not $v.nodeMetrics.priorityClassName))) -}}
true
{{- end -}}
{{- end }}

{{/*
priorityClassName for a pod spec. A per-workload override wins; otherwise the
chart-managed class is used when priorityClass.create is true; otherwise
nothing is rendered and the cluster default applies.
Usage: include "chart.priorityClassName" (dict "root" $ "override" .Values.valkey.priorityClassName)
*/}}
{{- define "chart.priorityClassName" -}}
{{- if .override -}}
{{- .override -}}
{{- else if .root.Values.priorityClass.create -}}
{{- include "chart.priorityClass.name" .root -}}
{{- end -}}
{{- end }}

{{/*
This function checks if a Kubernetes Secret exists for the given name.
If the Secret does not exist, it generates a new password and stores it in a global variable.
If the Secret exists, it retrieves the existing password from the Secret.
*/}}
{{- define "lookupSecret" -}}


{{- $secretName := printf "%s-valkey" .Values.fullnameOverride }}
{{- $lookupResult := lookup "v1" "Secret" .Release.Namespace $secretName }}

{{- if or (not $lookupResult) (not $lookupResult.data) }}

  {{- if not .global }}
  {{- $_ := set . "global" (dict) }}
  {{- end }}

  {{- if not .global.generatedPassword }}
  {{- $_ := set .global "generatedPassword" (randAlphaNum 32 | b64enc) }}
  {{- end }}

  {{- .global.generatedPassword }}

{{- else }}
{{- index $lookupResult.data "valkey-password" }}
{{- end }}
{{- end }}

{{/*
This function computes the SHA-256 hash of a base64-decoded password.
It is used to generate a checksum for the password, which can be used in annotations or other purposes.
*/}}
{{- define "getPasswordHash" -}}
{{- $password := . }}
{{- $hash := $password | b64dec | sha256sum }}
{{- $hash -}}
{{- end }}
