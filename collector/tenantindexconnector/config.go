package tenantindexconnector

import "errors"

// Config do conector que grava, em uma tenant separada, as tenants de cada trace.
type Config struct {
	// De onde vem a tenant: defina exatamente um dos dois.
	//
	// TenantAttribute é um atributo do resource, como tenant.id.
	TenantAttribute string `mapstructure:"tenant_attribute"`
	// TenantHeader é um header da requisição, como x-scope-orgid.
	// O receiver precisa de include_metadata: true.
	TenantHeader string `mapstructure:"tenant_header"`

	// IndexTenant é a tenant do índice. Spans recebidos nela não são indexados.
	IndexTenant string `mapstructure:"index_tenant"`
	// CacheSize é quantos pares (trace, tenant) lembrar para não gravar de novo.
	CacheSize int `mapstructure:"cache_size"`
}

func (c *Config) Validate() error {
	if (c.TenantAttribute == "") == (c.TenantHeader == "") {
		return errors.New("defina tenant_attribute ou tenant_header, e só um deles")
	}
	if c.IndexTenant == "" {
		return errors.New("index_tenant é obrigatório")
	}
	if c.CacheSize <= 0 {
		return errors.New("cache_size deve ser maior que zero")
	}
	return nil
}
