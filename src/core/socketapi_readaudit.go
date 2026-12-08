package core

import (
	"mogenius-operator/src/dtos"
	"mogenius-operator/src/store"
	"mogenius-operator/src/structs"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// auditSecretReads writes a read/secret entry for every Secret in items
// that is delivered with its values. It looks at what is actually sent,
// not at request flags: some list patterns never strip Secret data, and a
// list without values is no read access.
func (self *socketApi) auditSecretReads(datagram structs.Datagram, items []unstructured.Unstructured) {
	targets := store.SecretReadTargetsFromList(items)
	if len(targets) == 0 {
		return
	}
	store.AddReadsToAuditLog(self.logger, store.ReadAccessFromDatagram(store.ReadPatternSecret, datagram), targets)
}

func podLogsReadTarget(namespace, pod, container string) store.ReadTarget {
	return store.ReadTarget{
		Kind:       "Pod",
		ApiVersion: "v1",
		Namespace:  namespace,
		Name:       pod,
		Container:  container,
	}
}

// fileReadTarget names the pod or the PVC a file is downloaded from, as
// the requester addressed it (a PVC is read through a helper pod).
func fileReadTarget(file dtos.PvcFileRequestDto) store.ReadTarget {
	if file.Pod != "" {
		return store.ReadTarget{
			Kind:       "Pod",
			ApiVersion: "v1",
			Namespace:  file.Namespace,
			Name:       file.Pod,
			Container:  file.Container,
			Path:       file.Path,
		}
	}
	return store.ReadTarget{
		Kind:       "PersistentVolumeClaim",
		ApiVersion: "v1",
		Namespace:  file.Namespace,
		Name:       file.PvcName,
		Path:       file.Path,
	}
}
