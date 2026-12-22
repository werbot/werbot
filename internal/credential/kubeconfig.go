package credential

import "github.com/werbot/werbot/internal/connector/kubernetes"

// checkKubeconfig validates a kubeconfig credential (kubernetes.ParseKubeconfig),
// whose errors never echo the value.
func checkKubeconfig(v []byte) error {
	if _, err := kubernetes.ParseKubeconfig(v); err != nil {
		return invalid(err.Error())
	}
	return nil
}
