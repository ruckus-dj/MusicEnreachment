package main

import "strings"

// A publication event may be witnessed even if its CURRENT projection
// cannot be reconstructed. Neither is an input to the matching algorithm.
func (c control) publicationEvidence(id string) (status, reason string) {
	a := c.A[id]
	verified := c.CurrentVerified || c.CurrentByFile[id]
	if !verified && !c.PublishVerified {
		return "", "unverified_current"
	}
	switch a.Publish {
	case "none":
		return "none", "none"
	case "failed", "done":
		if a.Apply != "done" {
			return "", "different_apply"
		}
		if a.Publish == "failed" {
			return "failed", "failed"
		}
	default:
		return "", "unverified_publish"
	}
	p := a.Current
	if p == nil {
		return "done", "missing_current"
	}
	var missing []string
	if strings.TrimSpace(p.CatalogPolicy) == "" {
		missing = append(missing, "missing_catalog_policy")
	}
	if strings.TrimSpace(p.MetadataEdition) == "" {
		missing = append(missing, "missing_metadata_edition")
	}
	if len(missing) != 0 {
		return "done", strings.Join(missing, "+")
	}
	if !verified {
		return "done", "unverified_current"
	}
	v := c.Versions[id]
	if a.Selected == nil || p.Position != *a.Selected || p.SourceSHA256 != v.SHA256 ||
		p.AcceptedProbe != v.AcceptedProbe || strings.TrimSpace(p.Generation) == "" || !digestValid(p.OutputSHA256) {
		return "done", "different_current"
	}
	return "done", ""
}

func (c control) publicationExcluded() map[string]string {
	reasons := map[string]string{}
	for id := range c.A {
		if _, reason := c.publicationEvidence(id); reason != "" {
			reasons[id] = reason
		}
	}
	return reasons
}
