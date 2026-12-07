/*
 * Copyright (c) 2026 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package netpolicy

import (
	"fmt"
	"strings"
)

const maxDomainLength = 253

func NormalizeDomain(domain string) (string, error) {
	clean := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	clean = strings.TrimPrefix(clean, "*.")
	if clean == "" || len(clean) > maxDomainLength {
		return "", fmt.Errorf("invalid domain %q", domain)
	}
	for _, label := range strings.Split(clean, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", fmt.Errorf("invalid domain %q", domain)
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return "", fmt.Errorf("invalid domain %q", domain)
			}
		}
	}
	return clean, nil
}

func NormalizeDomains(domains []string) ([]string, error) {
	seen := map[string]bool{}
	result := []string{}
	for _, domain := range domains {
		clean, err := NormalizeDomain(domain)
		if err != nil {
			return nil, err
		}
		if !seen[clean] {
			seen[clean] = true
			result = append(result, clean)
		}
	}
	return result, nil
}

func Allowed(domains []string, name string) bool {
	host := strings.ToLower(strings.TrimSuffix(name, "."))
	for _, domain := range domains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}
