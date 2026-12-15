package mechops

import (
	"context"
	"sort"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// T-22 一屏统管的 FA 层数据。
//
// 为什么要单独一个接口，而不是塞进 /views/screen：那一条是 15 秒轮询的
// 站点级投影，返回的是「一个站点多少台设备在线」。FA 示意要的是「这条隧道
// 里六个功能体各自什么状态、成员是谁」——层级不同、刷新频率不同（FA 状态
// 由 T-13 的推导循环驱动，分钟级），合并会让站点级轮询被成员列表拖慢。
//
// 三条取数约定：
//
//  1. **一次 IN 查全部成员**，不按 FA 逐个查。一座隧道 6 类 FA、几十个成员，
//     N+1 在千级路网上是几百次往返。
//  2. **成员的实时状态取资源快照列**（mechops_resources.status），不 join
//     status_current。快照列由 persistState 同步维护，语义足够画一个方块，
//     而 join 会让这个只读接口依赖状态表的行数。
//  3. **桩号取成员里最小的非空值**。FA 自己没有桩号（功能体是逻辑单元），
//     隧道纵断面要按桩号摆位置，只能从成员设备上借——借不到就排在末尾，
//     不编造坐标。
const screenFAsLimit = 300

// ScreenFAMember is one device inside a functional asset, as the screen needs it.
type ScreenFAMember struct {
	ResourceID   uint64 `json:"resource_id"`
	ResourceCode string `json:"resource_code"`
	Name         string `json:"name"`
	ResourceType string `json:"resource_type"`
	Role         string `json:"role"`
	Group        string `json:"redundancy_group,omitempty"`
	// Status is the resource snapshot (online / degraded / offline / unknown /
	// maintenance / retired) — the same vocabulary the site schematic colours by.
	Status      string `json:"status"`
	StakeNumber string `json:"stake_number,omitempty"`
}

// ScreenFA is one functional asset with its members attached.
type ScreenFA struct {
	ID      uint64 `json:"id"`
	Code    string `json:"fa_code"`
	FaType  string `json:"fa_type"`
	NameZh  string `json:"name_zh"`
	NameEn  string `json:"name_en"`
	Pattern string `json:"pattern"`
	Level   int    `json:"fa_level"`

	SiteID      uint64 `json:"site_id"`
	SiteCode    string `json:"site_code"`
	SectionCode string `json:"section_code"`

	State       string `json:"state"`
	StateReason string `json:"state_reason,omitempty"`
	// Criticality drives both the tier (T-15) and the visual weight on screen.
	Criticality int `json:"criticality_weight"`
	// StakeNumber is borrowed from the members (lowest non-empty). Empty means
	// "cannot be placed on the profile", never zero.
	StakeNumber string `json:"stake_number,omitempty"`

	Members []ScreenFAMember `json:"members"`
}

// ScreenFASite is the grouping key the three schematics need.
type ScreenFASite struct {
	SiteID      uint64 `json:"site_id"`
	SiteCode    string `json:"site_code"`
	NameZh      string `json:"name_zh"`
	NameEn      string `json:"name_en"`
	SiteType    string `json:"site_type"`
	SectionCode string `json:"section_code"`
}

// ScreenFAPayload is the whole response.
type ScreenFAPayload struct {
	Items    []ScreenFA     `json:"items"`
	Sites    []ScreenFASite `json:"sites"`
	Total    int            `json:"total"`
	Returned int            `json:"returned"`
	Notes    []string       `json:"notes,omitempty"`
	ComputedAt string       `json:"computed_at"`
}

// ScreenFAQuery is the drill-down filter of GET /views/screen/fas.
type ScreenFAQuery struct {
	SectionCode string
	SiteCode    string
	// Level / State are validated against the closed sets (D-10): an invalid
	// value is a 400 mechops.invalid_argument, never silently ignored.
	Level int
	State string
}

// ScreenFAs assembles the FA layer for the big screen (no level/state filter).
func (s *Service) ScreenFAs(ctx context.Context, sc Scope, sectionCode, siteCode string) (*ScreenFAPayload, error) {
	return s.ScreenFAsWithQuery(ctx, sc, ScreenFAQuery{SectionCode: sectionCode, SiteCode: siteCode})
}

// ScreenFAsWithQuery is ScreenFAs with validated level/state filters.
func (s *Service) ScreenFAsWithQuery(ctx context.Context, sc Scope, q ScreenFAQuery) (*ScreenFAPayload, error) {
	if q.State != "" && !mechops.IsValidFaState(q.State) {
		return nil, invalid("state must be one of %v", mechops.AllFaStates())
	}
	if q.Level != 0 && (q.Level < mechops.FaLevelMin || q.Level > mechops.FaLevelMax) {
		return nil, invalid("level must be within %d..%d", mechops.FaLevelMin, mechops.FaLevelMax)
	}
	out := &ScreenFAPayload{
		Items: []ScreenFA{}, Sites: []ScreenFASite{},
		ComputedAt: time.Now().UTC().Format("2006-01-02T15:04:05Z07:00"),
	}
	if s.dep.FA == nil {
		out.Notes = append(out.Notes, "功能体仓储未接入，无法渲染 FA 示意。")
		return out, nil
	}
	// 与 Screen 同一套越权处理：不在自己路段范围内的 section 直接忽略，
	// 而不是返回 403——大屏是总览，多输一个筛选条件不该把整块打黑。
	if q.SectionCode != "" && !sc.AllDomains() && !containsString(sc.Domains, q.SectionCode) && !domAllowed(sc, "dom:"+q.SectionCode) {
		q.SectionCode = ""
	}

	domains, _ := domFilter(sc)
	faQuery := FaQuery{
		Page:        Page{Page: 1, PageSize: screenFAsLimit},
		Domains:     domains,
		SectionCode: q.SectionCode,
		SiteCode:    q.SiteCode,
		Level:       q.Level,
		State:       q.State,
	}
	if q.SiteCode != "" {
		// D-10: same subtree rule as the ledger / KPI wall. Unknown or foreign
		// site → empty payload, never "no filter".
		ids, found, serr := s.siteSubtreeIDs(ctx, domains, q.SiteCode)
		if serr != nil {
			return nil, serr
		}
		if !found {
			return out, nil
		}
		faQuery.SiteIDs, faQuery.SiteCode = ids, ""
	}
	fas, total, err := s.dep.FA.ListFAs(ctx, faQuery)
	if err != nil {
		return nil, err
	}
	out.Total = int(total)
	if total > int64(len(fas)) {
		out.Notes = append(out.Notes, "功能体数量超过单屏上限，已按站点与层级截断。")
	}
	if len(fas) == 0 {
		out.Returned = 0
		return out, nil
	}

	faIDs := make([]uint64, 0, len(fas))
	for _, fa := range fas {
		faIDs = append(faIDs, fa.ID)
	}
	members, err := s.dep.FA.ListMembersByFAIDs(ctx, faIDs)
	if err != nil {
		return nil, err
	}
	byFA := map[uint64][]*mechops.FaMember{}
	resIDs := make([]uint64, 0, len(members))
	seenRes := map[uint64]bool{}
	for _, m := range members {
		byFA[m.FaID] = append(byFA[m.FaID], m)
		if !seenRes[m.ResourceID] {
			seenRes[m.ResourceID] = true
			resIDs = append(resIDs, m.ResourceID)
		}
	}
	resources, err := s.resourcesByID(ctx, resIDs)
	if err != nil {
		return nil, err
	}

	siteSeen := map[string]bool{}
	for _, fa := range fas {
		item := ScreenFA{
			ID: fa.ID, Code: fa.FaCode, FaType: fa.FaType, Pattern: fa.Pattern,
			Level: fa.FaLevel, SiteID: fa.SiteID, SiteCode: fa.SiteCode,
			SectionCode: fa.SectionCode, State: fa.State, StateReason: fa.StateReason,
			Criticality: fa.CriticalityWeight, Members: []ScreenFAMember{},
		}
		if tpl, ok := mechops.FaTemplateByCode(firstNonEmpty(fa.TemplateCode, fa.FaType)); ok {
			item.NameZh, item.NameEn = tpl.NameZh, tpl.NameEn
		} else {
			item.NameZh, item.NameEn = fa.FaType, fa.FaType
		}
		for _, m := range byFA[fa.ID] {
			mem := ScreenFAMember{
				ResourceID: m.ResourceID, Role: m.MemberRole, Group: m.RedundancyGroup,
			}
			if res := resources[m.ResourceID]; res != nil {
				mem.ResourceCode = res.ResourceCode
				mem.Name = res.Name
				mem.ResourceType = res.ResourceType
				mem.Status = res.Status
				mem.StakeNumber = res.StakeNumber
			}
			if mem.Status == "" {
				mem.Status = mechops.StatusUnknown
			}
			if item.StakeNumber == "" || (mem.StakeNumber != "" && mem.StakeNumber < item.StakeNumber) {
				if mem.StakeNumber != "" {
					item.StakeNumber = mem.StakeNumber
				}
			}
			item.Members = append(item.Members, mem)
		}
		// 成员按角色排：必需件在前，冗余组居中，可选件在后——画示意时
		// 「谁坏了导致 FA 不可用」要能一眼按顺序读出来。
		sort.SliceStable(item.Members, func(i, j int) bool {
			ri, rj := roleRank(item.Members[i].Role), roleRank(item.Members[j].Role)
			if ri != rj {
				return ri < rj
			}
			return item.Members[i].ResourceID < item.Members[j].ResourceID
		})
		out.Items = append(out.Items, item)
		if fa.SiteCode != "" && !siteSeen[fa.SiteCode] {
			siteSeen[fa.SiteCode] = true
		}
	}
	out.Returned = len(out.Items)

	// 站点类型是三类示意的分流依据：隧道 → 纵断面，收费站/车道 → 车道图，
	// 其余 → 站区图。查一次站点表，不猜。
	if sites, _, serr := s.dep.Sites.ListScreenSites(ctx, domains, q.SectionCode, screenSiteLimit); serr == nil {
		for _, st := range sites {
			if !siteSeen[st.SiteCode] {
				continue
			}
			out.Sites = append(out.Sites, ScreenFASite{
				SiteID: st.SiteID, SiteCode: st.SiteCode,
				NameZh: st.NameZh, NameEn: st.NameEn,
				SiteType: st.SiteType, SectionCode: st.SectionCode,
			})
		}
	} else {
		out.Notes = append(out.Notes, "站点类型查询失败，示意将按 FA 类型推断分组。")
	}
	sort.Slice(out.Sites, func(i, j int) bool { return out.Sites[i].SiteCode < out.Sites[j].SiteCode })
	sort.SliceStable(out.Items, func(i, j int) bool {
		if out.Items[i].SiteCode != out.Items[j].SiteCode {
			return out.Items[i].SiteCode < out.Items[j].SiteCode
		}
		if out.Items[i].Level != out.Items[j].Level {
			return out.Items[i].Level > out.Items[j].Level
		}
		return out.Items[i].Code < out.Items[j].Code
	})
	return out, nil
}

// resourcesByID fetches member resources in chunks. The Page cap is 200, so a
// 300-FA screen with 10 members each needs several round trips, not one giant
// IN — and not 3000 point queries either.
func (s *Service) resourcesByID(ctx context.Context, ids []uint64) (map[uint64]*mechops.Resource, error) {
	out := make(map[uint64]*mechops.Resource, len(ids))
	const chunk = 200
	for i := 0; i < len(ids); i += chunk {
		end := i + chunk
		if end > len(ids) {
			end = len(ids)
		}
		rows, _, err := s.dep.Resources.ListResources(ctx, ResourceQuery{
			Page: Page{Page: 1, PageSize: chunk}, IDs: ids[i:end],
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[r.ID] = r
		}
	}
	return out, nil
}

func roleRank(role string) int {
	switch role {
	case mechops.FaMemberRequired:
		return 0
	case mechops.FaMemberRedundant:
		return 1
	case mechops.FaMemberOptional:
		return 2
	}
	return 3
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
