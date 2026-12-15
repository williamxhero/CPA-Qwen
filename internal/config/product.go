package config

// Qwen serves two plan families from different hosts. A selected credential's
// plan family decides its catalog address, so it must come from the record's
// own declared product whenever possible — never from a key prefix, and never
// from a guess about a custom host.

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Product is the Qwen plan family a credential belongs to.
type Product string

const (
	// ProductUnknown means the record declares no product. It is never a
	// valid reason to move a credential to a different host.
	ProductUnknown Product = ""
	// ProductTokenPlan is the Token Plan (compatible-mode) family.
	ProductTokenPlan Product = "token-plan"
	// ProductCodingPlan is the Coding Plan family.
	ProductCodingPlan Product = "coding-plan"
)

// modelStudioTokenPlanHost matches Alibaba ModelStudio Token Plan endpoints.
var modelStudioTokenPlanHost = regexp.MustCompile(`^token-plan(\.[a-z0-9-]+)*\.maas\.aliyuncs\.com$`)

// ParseProduct maps a declared product value. "" is unset, not invalid: it
// means the record carries no product. Any other unknown value is an error so
// callers report unavailability instead of treating it as unset.
func ParseProduct(raw string) (Product, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ProductUnknown, nil
	case string(ProductTokenPlan):
		return ProductTokenPlan, nil
	case string(ProductCodingPlan):
		return ProductCodingPlan, nil
	default:
		return ProductUnknown, fmt.Errorf("unsupported product")
	}
}

func endpointHostname(baseURL string) string {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(parsed.Hostname())
}

func codingPlanHostname(host string) bool {
	switch host {
	case "coding.dashscope.aliyuncs.com", "coding-intl.dashscope.aliyuncs.com":
		return true
	default:
		return false
	}
}

// IsCodingPlanHost reports whether the endpoint is an official Coding Plan
// service, so its catalog lives under the same host.
func IsCodingPlanHost(baseURL string) bool {
	return codingPlanHostname(endpointHostname(baseURL))
}

func qwenCloudTokenPlanHostname(host string) bool {
	switch strings.TrimSuffix(host, ".") {
	case "token-plan.maas.qianwenaiapi.com", "token-plan.maas.qwencloudapi.com":
		return true
	default:
		return false
	}
}

// IsQwenCloudTokenPlanHost reports whether the endpoint belongs to QwenCloud's
// China or international Token Plan service.
func IsQwenCloudTokenPlanHost(baseURL string) bool {
	return qwenCloudTokenPlanHostname(endpointHostname(baseURL))
}

// InferProduct returns the plan family of an OFFICIAL Qwen endpoint and
// ProductUnknown for every other host. Guessing a product for a custom host
// could send a credential to a host it was not selected for.
func InferProduct(baseURL string) Product {
	host := endpointHostname(baseURL)
	switch {
	case codingPlanHostname(host):
		return ProductCodingPlan
	case qwenCloudTokenPlanHostname(host), modelStudioTokenPlanHost.MatchString(host):
		return ProductTokenPlan
	default:
		return ProductUnknown
	}
}

// ValidateProductHost rejects a declaration that contradicts the plan family
// of its own endpoint. Both mismatch directions fail, so a record can never be
// moved to the other family. A Coding Plan declaration is accepted only on an
// official Coding Plan host because no other catalog path is documented; a
// Token Plan declaration is safe on a custom host because its catalog stays on
// that record's own endpoint. An empty endpoint is deferred to the caller that
// resolves it.
func ValidateProductHost(product Product, baseURL string) error {
	if product == ProductUnknown || strings.TrimSpace(baseURL) == "" {
		return nil
	}
	switch product {
	case ProductTokenPlan:
		if inferred := InferProduct(baseURL); inferred != ProductUnknown && inferred != ProductTokenPlan {
			return fmt.Errorf("declared product contradicts its endpoint")
		}
	case ProductCodingPlan:
		if !IsCodingPlanHost(baseURL) {
			return fmt.Errorf("declared product contradicts its endpoint")
		}
	default:
		return fmt.Errorf("unsupported product")
	}
	return nil
}
