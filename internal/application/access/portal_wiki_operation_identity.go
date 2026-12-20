package access

import (
	"crypto/sha256"
	"encoding/json"
	"hash"
	"reflect"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

type portalWikiTargetIdentity struct {
	valid  bool
	digest [32]byte
	refs   []any // exact opaque identity; never marshal/DeepEqual policy objects
}

type portalWikiIdentityBudget struct {
	raw, encoded, items int
}

// Inspect only fixed value-only projections below. Opaque policy objects are
// retained as comparable identities separately, never traversed or copied.
func (b *portalWikiIdentityBudget) plain(v reflect.Value, depth int) error {
	if depth > 16 {
		return ErrForbidden
	}
	if v.Type() == reflect.TypeOf(time.Time{}) {
		b.raw += 128
	} else {
		switch v.Kind() {
		case reflect.String:
			b.raw += v.Len()
		case reflect.Bool, reflect.Int, reflect.Int64, reflect.Uint, reflect.Uint64:
			b.raw += 32
		case reflect.Pointer:
			if !v.IsNil() {
				return b.plain(v.Elem(), depth+1)
			}
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				if !v.Type().Field(i).IsExported() {
					return ErrForbidden
				}
				if err := b.plain(v.Field(i), depth+1); err != nil {
					return err
				}
			}
		case reflect.Slice:
			if v.Len() > 4096 {
				return ErrForbidden
			}
			b.items += v.Len()
			if b.items > 16384 {
				return ErrForbidden
			}
			for i := 0; i < v.Len(); i++ {
				if err := b.plain(v.Index(i), depth+1); err != nil {
					return err
				}
			}
		default:
			return ErrForbidden
		}
	}
	if b.raw > 1<<20 {
		return ErrForbidden
	}
	return nil
}

type portalWikiIdentityWriter struct {
	hash   hash.Hash
	budget *portalWikiIdentityBudget
}

func (w portalWikiIdentityWriter) Write(p []byte) (int, error) {
	if len(p) > 8<<20-w.budget.encoded {
		return 0, ErrForbidden
	}
	w.budget.encoded += len(p)
	return w.hash.Write(p)
}

func capturePortalWikiTarget(t *PortalKBTarget) (portalWikiTargetIdentity, error) {
	var out portalWikiTargetIdentity
	if t == nil || t.resolver == nil || t.resolver.Employees == nil || t.resolver.Documents == nil ||
		t.resolver.Public == nil || t.resolver.Store == nil || len(t.reads) > 4096 || len(t.searches) > 4096 {
		return out, ErrForbidden
	}
	h := sha256.New()
	budget := &portalWikiIdentityBudget{}
	encoder := json.NewEncoder(portalWikiIdentityWriter{hash: h, budget: budget})
	value := func(v any) error {
		if err := budget.plain(reflect.ValueOf(v), 0); err != nil {
			return err
		}
		return encoder.Encode(v)
	}
	refs := func(values ...any) error {
		if len(out.refs)+len(values) > 32768 {
			return ErrForbidden
		}
		for _, v := range values {
			if v != nil && !reflect.TypeOf(v).Comparable() {
				return ErrForbidden
			}
			out.refs = append(out.refs, v)
		}
		return nil
	}
	if err := refs(t, t.resolver, t.resolver.Directory, t.resolver.Store, t.resolver.Employees,
		t.resolver.Public, t.resolver.Documents, t.public, t.privateSnapshot, t.descriptor.IndexingStrategy); err != nil {
		return out, err
	}
	if err := value(struct {
		Descriptor                              PortalKBDescriptor
		Principal                               types.Principal
		Caller                                  types.Caller
		Credential                              *types.TenantAPIKeyScope
		PrivateTenant                           uint64
		PrivateDocuments                        []string
		Enabled, Published, ReadsNil, SearchNil bool
	}{
		t.descriptor, t.principal, t.caller, t.credential, t.privateTenant, t.privateDocuments,
		t.resolver.Enabled, t.resolver.PublishedDefaults, t.reads == nil, t.searches == nil,
	}); err != nil {
		return out, err
	}
	snapshots := map[*types.EnterpriseReadSnapshot]int{}
	snapshot := func(s *types.EnterpriseReadSnapshot) error {
		if err := refs(s); err != nil {
			return err
		}
		if s == nil {
			return value(0)
		}
		if index, found := snapshots[s]; found {
			return value(index)
		}
		index := len(snapshots) + 1
		snapshots[s] = index
		if err := value(index); err != nil {
			return err
		}
		// Explicit plain snapshot values, including the JSON-omitted physical
		// discriminator. Repeated pointers are hashed once per comparison only.
		return value(struct {
			Snapshot types.EnterpriseReadSnapshot
			Epoch    string
		}{*s, s.CandidateEpoch})
	}
	if err := snapshot(t.privateSnapshot); err != nil {
		return out, err
	}
	if p := t.public; p != nil {
		if err := value(struct {
			User, KB    string
			Key, Tenant uint64
			Documents   []string
			Published   bool
		}{p.userID, p.kbID, p.keyID, p.tenantID, p.documents, p.portalPublishedDefault}); err != nil {
			return out, err
		}
		if err := snapshot(p.snapshot); err != nil {
			return out, err
		}
	}
	if err := refs(t.resolver.Public.store, t.resolver.Public.employees, t.resolver.Public.chunks,
		t.resolver.Documents.store, t.resolver.Documents.base, t.resolver.Documents.employees); err != nil {
		return out, err
	}
	if err := value(struct {
		Public          EnterprisePublicOptions
		DocumentEnabled bool
	}{t.resolver.Public.options, t.resolver.Documents.enabled}); err != nil {
		return out, err
	}
	for _, group := range [][]*DocumentReadGrant{t.reads, t.searches} {
		if err := value(len(group)); err != nil {
			return out, err
		}
		for _, g := range group {
			if g == nil || g.reader == nil {
				return out, ErrForbidden
			}
			if err := refs(g, g.reader, g.reader.store, g.reader.base, g.reader.employees, g.subject); err != nil {
				return out, err
			}
			if err := value(struct {
				User, KB, Document string
				Key, Tenant        uint64
				Operation          types.DocumentOperation
				Caller             types.Caller
				Credential         *types.TenantAPIKeyScope
				Public, Enabled    bool
				Subject            *types.DocumentSubjectGrant
			}{
				g.user, g.kb, g.document, g.key, g.tenant, g.operation, g.caller, g.credentialContext,
				g.public, g.reader.enabled, g.subject,
			}); err != nil {
				return out, err
			}
			if err := snapshot(g.snapshot); err != nil {
				return out, err
			}
		}
	}
	copy(out.digest[:], h.Sum(nil))
	out.valid = true
	return out, nil
}

func (identity portalWikiTargetIdentity) matches(target *PortalKBTarget) bool {
	current, err := capturePortalWikiTarget(target)
	if err != nil || !identity.valid || current.digest != identity.digest || len(current.refs) != len(identity.refs) {
		return false
	}
	for i, ref := range identity.refs {
		if current.refs[i] != ref {
			return false
		}
	}
	return true
}
