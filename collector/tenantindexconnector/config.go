package tenantindexconnector

import "errors"

// Config of the connector that records each trace's tenants in a separate tenant.
type Config struct {
	// Where the tenant comes from: set exactly one of the two.
	//
	// TenantAttribute is a resource attribute, such as tenant.id.
	TenantAttribute string `mapstructure:"tenant_attribute"`
	// TenantHeader is a request header, such as x-scope-orgid.
	// The receiver needs include_metadata: true.
	TenantHeader string `mapstructure:"tenant_header"`

	// IndexTenant is the index tenant. Spans received in it are not indexed.
	IndexTenant string `mapstructure:"index_tenant"`
	// IndexServices also records the service.name of the original spans, so that traces
	// can be searched by service. It writes one record per service, not only per tenant.
	IndexServices bool `mapstructure:"index_services"`
	// CacheSize is how many records to remember, to avoid writing them again.
	CacheSize int `mapstructure:"cache_size"`
}

func (c *Config) Validate() error {
	if (c.TenantAttribute == "") == (c.TenantHeader == "") {
		return errors.New("set either tenant_attribute or tenant_header, not both")
	}
	if c.IndexTenant == "" {
		return errors.New("index_tenant is required")
	}
	if c.CacheSize <= 0 {
		return errors.New("cache_size must be greater than zero")
	}
	return nil
}
