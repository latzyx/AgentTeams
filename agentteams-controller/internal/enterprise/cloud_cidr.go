package enterprise

import "net"

func validateCIDR(cidr string) (string, string, error) {
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		return "", "", err
	}
	return network.IP.String(), network.Mask.String(), nil
}
