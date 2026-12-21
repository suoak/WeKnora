package repository

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiNativeChannelMetadataBindingParsing(t *testing.T) {
	for _, mode := range []struct {
		name, input  string
		required, ok bool
	}{
		{"required", `{"datasource_id":"source","other":{"nested":1}}`, true, true},
		{"optional_null", `null`, false, true},
		{"optional_empty", ``, false, true},
		{"optional_unbound", `{}`, false, true},
		{"optional_bound", `{"datasource_id":"source"}`, false, true},
		{"required_missing", `{}`, true, false},
		{"duplicate_binding", `{"datasource_id":"source","datasource_id":"source"}`, true, false},
		{"duplicate_other", `{"datasource_id":"source","x":1,"x":2}`, true, false},
		{"null_binding", `{"datasource_id":null}`, true, false},
		{"object_binding", `{"datasource_id":{}}`, true, false},
		{"bad_identifier", `{"datasource_id":"a/b"}`, true, false},
		{"extra_value", `{"datasource_id":"source"} {}`, true, false},
		{"array", `[]`, false, false},
		{"oversize", strings.Repeat(" ", wikiNativeChannelRowLimit+1), true, false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			id, err := wikiNativeChannelSourceID([]byte(mode.input), mode.required)
			if mode.ok {
				require.NoError(t, err)
				if strings.Contains(mode.input, "datasource_id") {
					require.Equal(t, "source", id)
				} else {
					require.Empty(t, id)
				}
			} else {
				require.ErrorIs(t, err, types.ErrAssetNotVisible)
			}
		})
	}
}

func TestWikiNativeChannelTransportAccounting(t *testing.T) {
	budget := &wikiNativeChannelTransport{}
	for i := 0; i < 64; i++ {
		require.NoError(t, budget.reserve(wikiNativeChannelRowLimit))
	}
	require.Error(t, budget.reserve(1))
	require.EqualValues(t, 16<<20, budget.charged, "failed charges must not wrap or reset the counter")
	require.Error(t, (&wikiNativeChannelTransport{}).reserve(-1))
	require.Error(t, (&wikiNativeChannelTransport{}).reserve(wikiNativeChannelRowLimit+1))
	require.Error(t, (*wikiNativeChannelTransport)(nil).reserve(0))
}

var WikiNativeChannelDependencyForTest = errors.New("actual channel observation dependency identity")

// Test-only fixed negative orchestration; no source verifier/callback or proof
// can be provided by the caller. No output/guard/receipt is created here.
func CheckSelectedWikiChannelObservationForTest(query *gorm.DB, page *types.WikiPage, mode string) error {
	v, err := newWikiSelectedBrowserSourceVerifier(query, page.TenantID, page.KnowledgeBaseID)
	if err != nil {
		return err
	}
	if mode == "cumulative" {
		if err := query.Exec("UPDATE data_sources SET config=? WHERE id='browser-b-source'", `{"padding":"`+strings.Repeat("x", 64<<10)+`"}`).Error; err != nil {
			return err
		}
	}
	if mode == "unsupported_personal" || mode == "unsupported_connector" {
		channel := "feishu_personal"
		if mode == "unsupported_connector" {
			channel = "confluence"
		}
		if err := query.Exec("UPDATE knowledges SET channel=? WHERE id='browser-current-b' AND tenant_id=? AND knowledge_base_id=?", channel, page.TenantID, page.KnowledgeBaseID).Error; err != nil {
			return err
		}
	}
	observed, err := v.observeChannels(query, page)
	if err != nil {
		return err
	}
	switch mode {
	case "current":
	case "cancel_before":
		ctx, cancel := context.WithCancel(query.Statement.Context)
		cancel()
		current, err := v.observeChannels(query.WithContext(ctx), page)
		if current != nil {
			return errors.New("canceled channel observation returned comparison data")
		}
		return err
	case "config", "status":
		column, value := "config", `{"valid_current_binding_change":true}`
		if mode == "status" {
			column, value = "status", "paused"
		}
		if err := query.Exec("UPDATE data_sources SET "+column+"=? WHERE id='browser-b-source' AND tenant_id=? AND knowledge_base_id=?", value, page.TenantID, page.KnowledgeBaseID).Error; err != nil {
			return err
		}
		// This local published source still passes the real original proof;
		// the extra channel tuple must detect the changed valid binding itself.
		if _, err := v.proof(query, page); err != nil {
			return err
		}
	case "oversize":
		if err := query.Exec("UPDATE data_sources SET config=? WHERE id='browser-b-source'", strings.Repeat(" ", wikiNativeChannelRowLimit+1)).Error; err != nil {
			return err
		}
	case "config_blob":
		if err := query.Exec("UPDATE data_sources SET config=CAST(config AS BLOB) WHERE id='browser-b-source'").Error; err != nil {
			return err
		}
	case "cumulative":
		if err := types.ReserveWikiMetadataSourceBytes(query, 15<<20); err != nil {
			return errors.New("channel cumulative test could not reserve its bounded starting allowance")
		}
		for i := 0; i < 32; i++ {
			if err := v.recheckChannels(query, page, observed); err != nil {
				if i == 0 {
					return errors.New("channel cumulative test did not complete a repeated valid observation")
				}
				return err
			}
		}
		return errors.New("channel observations failed to charge repeated transport to their existing owner")
	case "growth", "dependency", "cancel", "cancel_dependency":
		const name = "test:native_channel_exact_fetch"
		hit := false
		var cancel context.CancelFunc
		if mode == "cancel" || mode == "cancel_dependency" {
			ctx, stop := context.WithCancel(query.Statement.Context)
			cancel = stop
			defer cancel()
			query = query.WithContext(ctx)
		}
		err := query.Callback().Row().Before("gorm:row").Register(name, func(work *gorm.DB) {
			if hit || !strings.Contains(work.Statement.SQL.String(), "FROM data_sources WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND (") {
				return
			}
			hit = true
			switch mode {
			case "growth":
				clean := query.Session(&gorm.Session{NewDB: true, Initialized: true}).Session(&gorm.Session{})
				_ = work.AddError(clean.Exec("UPDATE data_sources SET config=? WHERE id='browser-b-source'", strings.Repeat(" ", wikiNativeChannelRowLimit+1)).Error)
			case "dependency":
				_ = work.AddError(WikiNativeChannelDependencyForTest)
			case "cancel":
				cancel()
				_ = work.AddError(work.Statement.Context.Err())
			case "cancel_dependency":
				cancel()
				_ = work.AddError(errors.Join(
					WikiNativeChannelDependencyForTest, work.Statement.Context.Err(),
				))
			}
		})
		if err != nil {
			return err
		}
		defer query.Callback().Row().Remove(name)
		err = v.recheckChannels(query, page, observed)
		if !hit {
			return errors.New("channel exact-fetch negative was not exercised")
		}
		return err
	case "foreign_owner":
		observed.owner = &wikiSQLiteSnapshot{}
	case "expired":
		v.owner.active.Store(false)
		defer v.owner.active.Store(true)
	default:
		return types.ErrAssetNotVisible
	}
	return v.recheckChannels(query, page, observed)
}
