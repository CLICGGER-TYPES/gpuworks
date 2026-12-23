package store

import "testing"

func TestManagedDeploymentsAcrossTenants(t *testing.T) {
	s, model, rel := userTemplateWithMarketCopy(t)
	row, err := s.InferenceModelByModelID(model)
	if err != nil {
		t.Fatal(err)
	}
	var mine InferenceSpecRow
	for _, spec := range row.Specs {
		if spec.Source == "user" {
			mine = spec
		}
	}
	if err := s.DB().Create(&PrivateOrigin{TenantID: 2, OwnerAccountID: 7, PrivateID: mine.ID, LocalReleaseID: rel.ID, ConfigSHA: "sha"}).Error; err != nil {
		t.Fatal(err)
	}
	user := func(id uint, tenant TenantID, name string) *Deployment {
		return &Deployment{ID: id, TenantID: tenant, TemplateID: row.ID, TemplateSpecSource: "user", TemplateSpecName: name}
	}
	got, err := s.ManagedDeploymentsAcrossTenants([]*Deployment{
		{ID: 1, TenantID: 1, TemplateID: row.ID, TemplateSpecSource: CommunitySpecSource, TemplateSpecName: rel.LocalSpecName},
		user(2, 2, mine.Name), user(3, 1, mine.Name), user(4, 2, "another"),
		{ID: 5, TenantID: 2}, {ID: 6, TenantID: 2, TemplateID: row.ID, TemplateSpecSource: "upstream", TemplateSpecName: mine.Name},
	})
	if err != nil || len(got) != 2 || !got[1] || !got[2] {
		t.Fatalf("managed = %v, %v; want the copy's deployment and the derivative's in its own tenant", got, err)
	}
}
