{{- define "diverge.validateLockdownProfile" -}}
{{- $profile := "" -}}
{{- if .Values.global -}}
{{- $profile = (.Values.global.lockdownProfile | default "") | lower | trim -}}
{{- end -}}
{{- if $profile -}}
{{- if not (has $profile (list "standard" "regulated" "sovereign_cell")) -}}
{{- fail (printf "global.lockdownProfile must be one of standard, regulated, sovereign_cell (got %q)" $profile) -}}
{{- end -}}
{{- if or (eq $profile "regulated") (eq $profile "sovereign_cell") -}}
{{- if and .Values.server .Values.server.enabled .Values.server.tunnelProxy -}}
{{- if and .Values.server.tunnelProxy.service .Values.server.tunnelProxy.service.enabled (not (and .Values.server.tunnelProxy.authTokenSecretRef .Values.server.tunnelProxy.authTokenSecretRef.name)) -}}
{{- fail (printf "global.lockdownProfile=%s requires server.tunnelProxy.authTokenSecretRef.name when server.tunnelProxy.service.enabled=true" $profile) -}}
{{- end -}}
{{- if and .Values.server.tunnelProxy.authTokenResolverOnly (not (and .Values.server.tunnelProxy.wakeAuthTokenSecretRef .Values.server.tunnelProxy.wakeAuthTokenSecretRef.name)) -}}
{{- fail (printf "global.lockdownProfile=%s requires server.tunnelProxy.wakeAuthTokenSecretRef.name when server.tunnelProxy.authTokenResolverOnly=true" $profile) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if eq $profile "sovereign_cell" -}}
{{- if and .Values.server .Values.server.enabled .Values.server.rbac .Values.server.rbac.clusterWidePodAccess -}}
{{- fail "global.lockdownProfile=sovereign_cell forbids server.rbac.clusterWidePodAccess=true; use namespace-scoped targetNamespaces" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
