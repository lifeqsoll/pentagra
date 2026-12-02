package serviceapi

import "testing"

func FuzzParseServiceAPIPayloadIsBoundedAndDoesNotPanic(f *testing.F) {
	f.Add([]byte(`{"version":"1.0","git_version":"v1.2.3"}`))
	f.Add([]byte(`{"ApiVersion":"1.41","Containers":[]}`))
	f.Add([]byte(`{"apiVersion":"v1","kind":"NamespaceList","items":[]}`))
	f.Add([]byte(`{"apiVersion":"v1","kind":"NamespaceList","kind":"Other","items":[]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxAPIResponse {
			t.Skip()
		}
		_, _ = parsePayload(searchModule, "/", data)
		_, _ = parsePayload(dockerModule, dockerVersionPath, data)
		_, _ = parsePayload(dockerModule, "/v1.41/containers/json", data)
		_, _ = parsePayload(kubernetesModule, kubeVersionPath, data)
		_, _ = parsePayload(kubernetesModule, "/api/v1/namespaces", data)
	})
}
