// This checks syntactic entry points, not reachability or runtime ownership.
// It consumes the existing go list inventory, including files with no imports.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

// Each row is a multiset for one caller. & is a value, @ an interface
// declaration. A moved or removed reference also requires review.
const routes = `
api registerGenreCatalog Search
api registerSourceArtifactCleanup Candidates
catalog CatalogProvider @Candidates
catalog/musicbrainz Transport @Search @Lookup @Discography
catalog/musicbrainz Catalog.discoverArtist Discography
catalog/musicbrainz Catalog.fetchRecoveryCard Lookup
catalog/musicbrainz Catalog.lookupRelease Lookup
catalog/musicbrainz Catalog.matchingCatalogArtistFit Lookup
catalog/musicbrainz Catalog.recoveryPage Search
catalog/musicbrainz Catalog.recoveryParticipantCatalog Discography
catalog/musicbrainz Catalog.retrieveLocalAlbumFirstStage Search
cmd/matching-replay liveProbe.checkShortlist CheckRecoveryEdition
integrations/lrclib Provider.FindLyrics Lookup
service MatchingAcquisitionService.routeRecovery Candidates
service MatchingApplyKey Candidates
service MatchingLocalCatalogSnapshotService.CalculateLayout Candidates
service NewPublicationLyricsResolver Lookup
service ProviderFactory.lookupAcoustIDSnapshot Lookup
service ProviderFetchService.ResumeMatchingLocalRecheckMusicBrainz Candidates
service ProviderFetchService.RetrieveMatchingLocalRecheckMusicBrainzAtSource Candidates
service PublicationAssetPreparer.PrepareAutomaticAlbumFirstLyrics Lookup
service PublicationLyricsLookup @Lookup
service calculateArtist Candidates
service calculateCurrentFallbackLayout Candidates
service searchPublishedCatalog Candidates
app Run NewSetup NewCatalogHTTPClientWithCooldown NewClientWithHTTPClient NewProviderFactory &ScorePublicationMatchingCapture &ScorePublicationMatchingCapture &ScorePublicationMatchingLayoutCapture &ScorePublicationMatchingLayoutCapture &ScoreSecondaryEdition &ScoreSecondaryEdition
catalog/musicbrainz Catalog.discoverArtist SearchArtists
catalog/musicbrainz Catalog.recoveryPage SearchArtists
catalog/musicbrainz RecoveryParticipantHeaders LookupArtist BrowseReleasesByArtist
catalog/musicbrainz Transport @SearchArtists
cmd/matching-replay conflictReport.compare CalculateCurrentArtistResult
cmd/matching-replay liveProbe.albumFirstReleaseIDs LookupRelease &SearchReleases &SearchRecordings
cmd/matching-replay liveProbe.albums SearchReleases
cmd/matching-replay liveProbe.checkShortlist SelectRecoveryLayout
cmd/matching-replay liveProbe.compareSteps SelectRecoveryLayout SelectRecoveryLayout
cmd/matching-replay liveProbe.participants SearchArtists
cmd/matching-replay liveProbe.recordingHeaders SearchRecordings
cmd/matching-replay newLiveProbe NewCatalogHTTPClientWithCooldown NewProviderFactory MusicBrainzForConfig
cmd/matching-replay row.replay CalculateCurrentArtistResult
integrations/musicbrainz Checker @CheckConnectivity
persistence readPublicationReconciliationSnapshotTx &MusicBrainz
persistence filterHandledSourceCleanupAssessment &Candidates:assessment
persistence SetupManagerRepository.admitPublicationSourceCleanupTx &Candidates:assessment
api incomingGroupsResult &Candidates:file.TagCorrection:field:Candidates
cmd/matching-replay comparison.results &Candidates:result:field:Candidates
persistence validateCanonicalArtistHeadersAdvance &Discography:output:element
persistence SetupManagerRepository.StartPublicationLyricsLookup &Lookup:start:field:Lookup
service MatchingAcquisitionService.commitStep &Discography:step:field:Discography
service MusicBrainzTTLSweep.admit &Discography:intent:field:Discography
api incomingTagEncodingResult &Candidates:member.Report:len:0 &Candidates:memberBody:append:0
catalog/musicbrainz Catalog.discoverRecovery &Candidates:plan:len:0
cmd/matching-replay isrcReport.add &Candidates:plan:len:0 &Candidates:plan:len:0
cmd/matching-replay replayModes &Candidates:result:slices.Clone:0
cmd/matching-replay expenses.add &Lookup:row:e.Lookup.add:0
tagencoding Analyze &Candidates:report:append:0 &Candidates:report:sortCandidates:0
persistence pendingFallbackDeadline &Search:missing:tx.NewRaw:8
persistence validatePublicationSourceCleanupExecutionInputsPhaseTx &Candidates:assessment:filterHandledSourceCleanupCandidatesExcept:2 &Candidates:assessment:len:0 &Candidates:assessment:verifyCleanupCandidateFacts:2
persistence SetupManagerRepository.admitPublicationSourceCleanupTx &Candidates:assessment:len:0 &Candidates:assessment:len:0 &Candidates:assessment:len:0 &Candidates:assessment:len:0
persistence SetupManagerRepository.admitPublicationSourceCleanupTx &Candidates:assessment:hasExistingSourceAnalysisWorkHold:2 &Candidates:assessment:verifyCleanupCandidateFacts:2
persistence SetupManagerRepository.admitPublicationSourceCleanupTx &Candidates:assessment:hasExistingCleanupOwner:2 &Candidates:assessment:hasExistingCleanupOwner:2 &Candidates:assessment:hasExistingCleanupOwner:2
persistence detectSourceTagEncoding &Candidates:report:len:0
persistence IncomingMatchCandidateRepository.ReadMatchingLocalRecheckPublicationCandidates &Candidates:preflight:append:0
persistence correctedIncomingTagEncodingReport &Candidates:member.Report:append:1 &Candidates:member.Report:len:0 &Candidates:member.Report:len:0
persistence readPublicationSourceCleanupAssessmentTx &Candidates:assessment:append:0 &Candidates:assessment:sort.Slice:0
persistence recheckCleanupAdmissionSnapshots &Candidates:current:len:0 &Candidates:current:hasExistingSourceAnalysisWorkHold:2
service ProviderArtwork.acquireAutomaticFirstSavedCover &Candidates:candidates:resolveLocalReleaseCover:1 &Candidates:candidates:persistence.ReleaseCoverCandidateSetSHA256:0
service IdentificationTrial.Replay &Candidates:result:len:0
service incomingTagDisplay &Candidates:report:len:0
service NewCachedPublicationLyricsResolver &Lookup:client:mediacache.Bind:3
service planFirstPublicationLyrics &Lookup:prepared:publicationLyricsLookupMetadata:0
service ReleaseCoverResolver.Resolve &Candidates:candidates:resolveLocalReleaseCover:1
service ReleaseCoverResolver.ResolveSaved &Candidates:candidates:resolveLocalReleaseCover:1
service renderMatchingGroupResult &Candidates:groupEval:append:0 &Candidates:groupEval:sort.Slice:0
policy PlanISRCRecovery &Candidates:plan:append:0 &Candidates:plan:sort.Slice:0
persistence catalogMatchPlan.targets &MusicBrainz
service localComparisonKey &MusicBrainz
service MatchingLocalRecheckService.settle &MusicBrainz &MusicBrainz
service recheckLocalGlobal &MusicBrainz
service LibraryPublications.reconcileProviderTags &MusicBrainz
service matchingEdition &MusicBrainz
service ScorePublicationMatchingCapture &MusicBrainz
integrations/musicbrainz Client.CheckConnectivity CheckConnectivityWithBasicAuth
integrations/musicbrainz Client.CheckConnectivityWithBasicAuth Do NewRequestWithContext
integrations/musicbrainz NewGovernedHTTPClient NewCatalogHTTPClient
integrations/musicbrainz NewCatalogHTTPClient NewCatalogHTTPClientWithCooldown
integrations/musicbrainz NewProvider NewGovernedHTTPClient NewClientWithHTTPClient
integrations/musicbrainz Provider.BrowseRecordingsByRelease recordingPage
integrations/musicbrainz Provider.BrowseReleasesByArtist browseReleases
integrations/musicbrainz Provider.BrowseReleasesByGroup browseReleases
integrations/musicbrainz Provider.GenrePage get
integrations/musicbrainz Provider.LookupArtist lookup
integrations/musicbrainz Provider.LookupRecording lookup
integrations/musicbrainz Provider.LookupRelease lookup
integrations/musicbrainz Provider.LookupReleaseURLRelations LookupRelease
integrations/musicbrainz Provider.ReleaseSummary lookup
integrations/musicbrainz Provider.SearchArtists getPage
integrations/musicbrainz Provider.SearchRecordings getPage
integrations/musicbrainz Provider.SearchReleases getPage
integrations/musicbrainz Provider.browseReleases getPage
integrations/musicbrainz Provider.get Do NewRequestWithContext
integrations/musicbrainz Provider.getPage get
integrations/musicbrainz Provider.lookup get
integrations/musicbrainz Provider.recordingPage getPage
integrations/musicbrainz basicAuthTransport.RoundTrip RoundTrip
integrations/musicbrainz exchangeTransport.RoundTrip RoundTrip
integrations/musicbrainz governedTransport.RoundTrip RoundTrip
integrations/musicbrainz preWireTransport.RoundTrip RoundTrip
integrations/musicbrainz selfHostedThrottleTransport.RoundTrip RoundTrip
jobs CurrentArtistCalculationWorker.Work ReevaluateMatching &ReevaluateCurrentMatching ScoreAutomaticArtist
jobs PublishedSearchWorker.Work SearchPublishedAlbum
jobs currentArtistCalculationRepository @ReevaluateMatching
matching ChooseTrial previewTrial
matching PreviewTrial ScoreTrack
matching previewTrial PreviewTrial
service CalculateArtistDeliveryResult calculateArtist
service CalculateCurrentArtistResult CalculateArtistDeliveryResult CalculateArtistDeliveryResult
service CalculateCurrentFallbackLayout calculateCurrentFallbackLayout
service CalculateMatchingLayoutStage calculateMatchingLayout
service CheckRecoveryEdition SelectRecoveryLayout
service GenreCatalogService.RefreshDelivery MusicBrainzForConfig LoadGenreCatalog
service GenrePageReader @GenrePage
service IdentificationTrial.Replay ChooseTrial
service IncomingMatchingReconciliation.changedLocalLayout scoreLocalEditions CalculateLayout scoreLocalEditions scoreLocalEditions
service IncomingMatchingReconciliation.reviewLocalEditions changedLocalLayout
service IncomingMatchingReconciliation.searchLocalCatalog changedLocalLayout
service LibraryArtistPhotos.load LookupArtistURLRelationsForConfig
service LibraryReleaseRematch.CatalogMatchCandidate &scoreCatalogMatch
service LibraryReleaseRematch.ConfirmCatalogMatch &scoreCatalogMatch
service LibraryReleaseRematch.PreviewCatalogMatch &scoreCatalogMatch
service LoadGenreCatalog GenrePage
service LocalProviderCatalog.hydrateReleaseRecordings LookupRecording
service LocalProviderRecordingHydrator @LookupRecording
service MatchingAcquisitionService.WorkCurrentFallbackCalculation calculateCurrentFallbackLayout
service MatchingLocalCatalogSnapshotService.CalculateLayout score
service MatchingLocalRecheckService.settle RecheckMatchingLayout
service MatchingLocalService.Suggestions calculateMatchingLayout
service MusicBrainzTTLSweep.Sweep &scorePublishedChanges
service MusicBrainzTTLSweep.deliverEditionDelta RecheckPublishedEditions &scorePublishedChanges &scorePublishedChanges
service ProviderArtwork.ensureAppleMusicFront LookupReleaseURLRelations
service ProviderFactory.LookupReleaseURLRelations MusicBrainz LookupReleaseURLRelations
service ProviderFactory.MusicBrainz musicBrainzForConfig
service ProviderFactory.MusicBrainzForConfig musicBrainzForConfig
service ProviderFactory.musicBrainzForConfig NewProvider
service ProviderFetchService.BrowseReleasesByArtist fetchProviderResponse BrowseReleasesByArtist
service ProviderFetchService.ExecuteCatalogEntity fetchProviderResponsePinnedAcceptedMissingOnly LookupRelease LookupRecording
service ProviderFetchService.ExecuteDurableOperationDelivery MusicBrainzForConfig LookupArtist LookupRelease LookupRecording ReleaseSummary SearchReleases SearchRecordings SearchArtists BrowseReleasesByArtist
service ProviderFetchService.LookupArtistURLRelationsForConfig fetchProviderResponseForConfig LookupArtist
service ProviderFetchService.LookupRecording fetchProviderResponse LookupRecording
service ProviderFetchService.LookupRelease fetchProviderResponse LookupRelease
service ProviderFetchService.LookupReleaseURLRelations &LookupRelease
service ProviderFetchService.RefreshMusicBrainzGroup MusicBrainzForConfig &BrowseReleasesByGroup
service ProviderFetchService.SearchArtists fetchProviderResponse SearchArtists
service ProviderFetchService.PublishedSearch &EvaluatePublishedCatalog ScorePublishedSearch searchPublishedCatalog
service PublishedSearch.SearchPublishedAlbum EvaluatePublishedCatalog &scorePublishedChanges &scorePublishedChanges
service ProviderFetchService.SearchRecordings fetchProviderResponse SearchRecordings
service ProviderFetchService.SearchReleases fetchProviderResponse SearchReleases
service ProviderFetchService.browseRecordingCards MusicBrainzForConfig MusicBrainzForConfig BrowseRecordingsByRelease
service ProviderFetchService.ensureArtistCardForConfig fetchProviderResponsePinnedAcceptedMissingOnly LookupArtist
service ProviderFetchService.executeMandatoryArtistSearch MusicBrainzForConfig SearchArtists
service ProviderFetchService.loadDiscography MusicBrainzForConfig BrowseReleasesByArtist
service ProviderFetchService.probeRecording LookupRecording
service PublishedEditionRechecker.RecheckPublishedEditions &comparePublishedEditions
service RecheckMatchingLayout recheckLocalGlobal
service RecoveryRecordings.FetchRecoverySnapshot LookupRelease
service ReevaluateCurrentMatching CalculateCurrentArtistResult CalculateCurrentFallbackLayout
service ScoreAutomaticArtist calculateArtist
service ScorePublicationMatchingCapture ScoreTrack
service ScorePublicationMatchingLayoutCapture ScorePublicationMatchingCapture
service ScoreSecondaryEdition scorePublishedChanges
service SelectRecoveryLayout calculateMatchingLayout
service SetupService.checkMusicBrainzConnectivity @CheckConnectivityWithBasicAuth CheckConnectivityWithBasicAuth CheckConnectivity
service calculateArtist CalculateMatchingLayoutStage
service calculateCurrentFallbackLayout CalculateMatchingLayoutStage
service calculateMatchingLayout scoreMatchingGraph
service catalogTransport.Lookup lookup fetchProviderResponsePinnedWithMode &LookupRelease &LookupArtist &LookupRecording
service catalogTransport.Search fetchProviderResponseForConfig SearchRecordings fetchProviderResponseForConfig SearchReleases
service catalogTransport.SearchArtists fetchProviderResponseForConfig SearchArtists
service comparePublishedEditions rankPublishedEditions
service compatibleRematchPairs ScoreTrack
service evaluateMatchingGroup calculateMatchingLayout
service fetchProviderResponse fetchProviderResponsePinned
service fetchProviderResponseForConfig fetchProviderResponseForConfigAccepted
service fetchProviderResponseForConfigAccepted fetchProviderResponsePinnedAccepted
service fetchProviderResponsePinned fetchProviderResponsePinnedAccepted
service fetchProviderResponsePinnedAccepted fetchProviderResponsePinnedAcceptedMissingOnly
service fetchProviderResponsePinnedAcceptedMissingOnly fetchProviderResponsePinnedWithMode
service fetchProviderResponsePinnedWithMode MusicBrainzForConfig MusicBrainzForConfig request request
service fetchRecoveryRecording LookupRecording
service incomingMatchingLocalLayoutCalculator @CalculateLayout
service libraryArtistPhotoProviderFactory @LookupArtistURLRelationsForConfig
service publishedEditionRechecker @RecheckPublishedEditions
service rankPublishedEditions PreviewTrial
service recheckLocalGlobal CalculateMatchingLayoutStage
service releaseArtworkURLReader @LookupReleaseURLRelations
service reviewCatalog scoreMatchingGraph
service scoreCatalogMatch PreviewTrial
service scoreLocalEditions score
service localComparison.score CalculateMatchingLayoutStage
persistence ProviderCacheRepository.ScorePublishedSearch score
persistence ProviderCacheRepository.ReviewPublishedEditionPairs score
persistence ProviderCacheRepository.ReviewPublishedLocalChanges score
persistence ProviderCacheRepository.reviewArtistAlbum score
persistence SetupManagerRepository.ApplyPublishedEditions score
persistence secondaryEdition.bind score
service scoreMatchingGraph PreviewTrial
service scorePublishedChanges rankPublishedEditions
service searchPublishedCatalog rankPublishedEditions
`

const mb = "integrations/musicbrainz"

type source struct{ Pkg, Path string }
type inventory map[string][]string

func (m inventory) add(owner, name string) {
	m[owner] = append(m[owner], name)
}

func (m inventory) compare(want inventory) error {
	var differences []string
	for owner, refs := range want {
		slices.Sort(refs)
		slices.Sort(m[owner])
		if !slices.Equal(refs, m[owner]) {
			differences = append(differences, fmt.Sprintf("%s: allowed %v, found %v", owner, refs, m[owner]))
		}
	}
	for owner, refs := range m {
		if want[owner] == nil {
			differences = append(differences, fmt.Sprintf("%s: unclassified %v", owner, refs))
		}
	}
	if len(differences) != 0 {
		slices.Sort(differences)
		return fmt.Errorf("catalog entry points:\n%s", strings.Join(differences, "\n"))
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	want := inventory{}
	names := map[string]bool{"NewClient": true, "NewClientWithGate": true, "ChooseTrial": true}
	for line := range strings.Lines(routes) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		for _, ref := range fields[2:] {
			want.add(fields[0]+" "+fields[1], ref)
			name, _, _ := strings.Cut(strings.TrimLeft(ref, "&@"), ":")
			names[name] = true
		}
	}
	if err := examples(names); err != nil {
		return err
	}
	var files []source
	if err := json.NewDecoder(os.Stdin).Decode(&files); err != nil {
		return err
	}
	found := inventory{}
	for _, file := range files {
		data, err := os.ReadFile(file.Path)
		if err != nil {
			return err
		}
		pkg := strings.TrimPrefix(file.Pkg, "internal/")
		if err := found.collect(pkg, file.Path, data, names); err != nil {
			return err
		}
	}
	return found.compare(want)
}

// Never filter on the import spelling. A method can be called in another
// file through a local interface, an alias, embedding or a method expression.
func relevant(data []byte, names map[string]bool) bool {
	for i := 0; i < len(data); {
		start := i
		for i < len(data) {
			b := data[i]
			if !(b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9') {
				break
			}
			i++
		}
		if i > start && names[string(data[start:i])] {
			return true
		}
		i++
	}
	return false
}

func symbol(expr ast.Expr) string {
	switch v := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return v.Sel.Name
	case *ast.StarExpr:
		return symbol(v.X)
	case *ast.IndexExpr:
		return symbol(v.X)
	case *ast.IndexListExpr:
		return symbol(v.X)
	}
	return ""
}

func enclosing[T ast.Node](parents []ast.Node) T {
	for i := len(parents) - 1; i >= 0; i-- {
		if node, ok := parents[i].(T); ok {
			return node
		}
	}
	var zero T
	return zero
}

func ownerName(stack []ast.Node) string {
	if fn := enclosing[*ast.FuncDecl](stack); fn != nil {
		if fn.Recv != nil {
			return symbol(fn.Recv.List[0].Type) + "." + fn.Name.Name
		}
		return fn.Name.Name
	}
	if typ := enclosing[*ast.TypeSpec](stack); typ != nil {
		return typ.Name.Name
	}
	return "<initializer>"
}

const providerAPI = " Endpoint LookupArtist LookupRelease LookupRecording LookupReleaseURLRelations SearchArtists SearchReleases SearchRecordings BrowseRecordingsByRelease BrowseReleasesByArtist BrowseReleasesByGroup GenrePage ReleaseSummary "
const clientAPI = " CheckConnectivity CheckConnectivityWithBasicAuth "

func (found inventory) collect(pkg, filename string, data []byte, names map[string]bool) error {
	if pkg != mb && !relevant(data, names) {
		return nil
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, filename, data, 0)
	if err != nil {
		return err
	}
	imports := map[string]string{}
	for _, spec := range file.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return err
		}
		alias := path.Base(p)
		if spec.Name != nil {
			alias = spec.Name.Name
		}
		if alias == "." && (strings.HasSuffix(p, "/"+mb) || strings.HasSuffix(p, "/matching") || p == "context") {
			return fmt.Errorf("%s: ambiguous dot import %s", filename, p)
		}
		imports[alias] = p
	}
	visit := func(node ast.Node, stack []ast.Node) error {
		if fn, ok := node.(*ast.FuncDecl); ok && pkg == mb && fn.Recv != nil && fn.Name.IsExported() {
			recv := symbol(fn.Recv.List[0].Type)
			if api := map[string]string{"Provider": providerAPI, "Client": clientAPI}[recv]; api != "" && !strings.Contains(api, " "+fn.Name.Name+" ") {
				return fmt.Errorf("%s: unclassified %s.%s", filename, recv, fn.Name)
			}
		}
		id, ok := node.(*ast.Ident)
		if !ok || !names[id.Name] || len(stack) == 0 {
			return nil
		}
		parent := stack[len(stack)-1]
		if fn, ok := parent.(*ast.FuncDecl); ok && fn.Name == id {
			return nil
		}
		owner := ownerName(stack)
		key := pkg + " " + owner
		if field, ok := parent.(*ast.Field); ok && slices.Contains(field.Names, id) {
			if _, method := field.Type.(*ast.FuncType); method && enclosing[*ast.InterfaceType](stack) != nil {
				found.add(key, "@"+id.Name)
			}
			return nil
		}
		expr := ast.Expr(id)
		var qual string
		if sel, ok := parent.(*ast.SelectorExpr); ok && sel.Sel == id {
			expr = sel
			stack = stack[:len(stack)-1]
			if x, ok := sel.X.(*ast.Ident); ok && x.Obj == nil {
				qual = imports[x.Name]
			}
		}
		for len(stack) > 0 {
			if p, ok := stack[len(stack)-1].(*ast.ParenExpr); ok && p.X == expr {
				expr = p
				stack = stack[:len(stack)-1]
			} else {
				break
			}
		}
		call := enclosing[*ast.CallExpr](stack)
		direct := call != nil && call.Fun == expr
		ref := id.Name
		switch id.Name {
		case "Candidates", "Lookup", "Search", "Discography":
			// Bind common field exceptions to the caller, receiver, callee
			// and argument position. A bare method value is never a call.
			sel, ok := parent.(*ast.SelectorExpr)
			if !ok || sel.Sel != id {
				return nil
			}
			if !direct {
				ref += ":" + selectorPath(sel.X)
				if call != nil && slices.Contains(call.Args, expr) {
					ref += ":" + selectorPath(call.Fun) + ":" + strconv.Itoa(slices.Index(call.Args, expr))
				} else if kv, ok := stack[len(stack)-1].(*ast.KeyValueExpr); ok && kv.Value == expr {
					ref += ":field:" + selectorPath(kv.Key)
				} else if lit, ok := stack[len(stack)-1].(*ast.CompositeLit); ok && slices.Contains(lit.Elts, expr) {
					ref += ":element"
				} else if symbol(sel.X) != "Transport" && !boundValue(stack, expr) {
					return nil
				}
			}
		case "score":
			// Only selector references can enter these private methods.
			sel, ok := parent.(*ast.SelectorExpr)
			if !ok || sel.Sel != id || (pkg != "service" && pkg != "persistence") {
				return nil
			}
		case "NewSetup":
			if !direct || !injectedChecker(call, stack, imports) {
				return fmt.Errorf("%s: setup requires the shared MusicBrainz checker", set.Position(id.Pos()))
			}
		case "NewClient":
			if pkg != mb && !strings.HasSuffix(qual, "/"+mb) {
				return nil
			}
		case "GenrePage", "ReleaseSummary":
			if expr == id || strings.HasSuffix(qual, "/persistence/catalogdb") || strings.HasSuffix(qual, "/"+mb) {
				return nil // data types
			}
		case "MusicBrainz":
			if _, selector := parent.(*ast.SelectorExpr); !selector {
				return nil // fields in matching snapshots
			}
		case "request":
			if !strings.HasPrefix(owner, "fetchProviderResponse") {
				return nil
			}
			if !direct && call != nil && strings.HasPrefix(symbol(call.Fun), "fetchProviderResponse") && slices.Contains(call.Args, expr) {
				return nil
			}
		case "lookup":
			if pkg != mb && owner != "catalogTransport.Lookup" {
				return nil
			}
			if assign, ok := parent.(*ast.AssignStmt); ok && slices.Contains(assign.Lhs, expr) {
				return nil
			}
		case "Do", "RoundTrip", "get", "getPage", "recordingPage", "browseReleases", "NewRequestWithContext":
			if pkg != mb || expr == id {
				return nil
			}
		}
		if !direct {
			ref = "&" + ref
		}
		found.add(key, ref)
		if pkg == "service" && !strings.HasPrefix(owner, "fetchProviderResponse") &&
			(strings.Contains(providerAPI, " "+id.Name+" ") || id.Name == "lookup") {
			if fn := enclosing[*ast.FuncDecl](stack); fn != nil && hasFetch(fn.Body) && !inFetchCallback(stack) {
				return fmt.Errorf("%s: provider reference outside delivery callback", set.Position(id.Pos()))
			}
		}
		if direct && pkg == "service" {
			if err := checkContext(call, stack, imports); err != nil {
				return fmt.Errorf("%s: %w", set.Position(id.Pos()), err)
			}
		}
		return nil
	}
	ast.PreorderStack(file, nil, func(node ast.Node, stack []ast.Node) bool {
		if err == nil {
			err = visit(node, stack)
		}
		return err == nil
	})
	return err
}

func selectorPath(expr ast.Expr) string {
	switch v := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return selectorPath(v.X) + "." + v.Sel.Name
	}
	return "?"
}

// Follow only local single bindings in the composition root. Reject
// reassignment, shadowing and indirect construction instead of guessing.
func injectedChecker(call *ast.CallExpr, stack []ast.Node, imports map[string]string) bool {
	fn := enclosing[*ast.FuncDecl](stack)
	if fn == nil || len(call.Args) != 5 {
		return false
	}
	arg := call.Args[4]
	for _, constructor := range []string{"NewClientWithHTTPClient", "NewCatalogHTTPClientWithCooldown"} {
		id, ok := ast.Unparen(arg).(*ast.Ident)
		if !ok || id.Obj == nil {
			return false
		}
		decl, ok := id.Obj.Decl.(*ast.AssignStmt)
		if !ok || decl.Tok != token.DEFINE || len(decl.Lhs) != 1 || len(decl.Rhs) != 1 {
			return false
		}
		init, ok := decl.Rhs[0].(*ast.CallExpr)
		if !ok || len(init.Args) == 0 {
			return false
		}
		sel, ok := init.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != constructor {
			return false
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Obj != nil || !strings.HasSuffix(imports[pkg.Name], "/"+mb) {
			return false
		}
		shared := constructor == "NewCatalogHTTPClientWithCooldown"
		if shared {
			if len(init.Args) != 4 {
				return false
			}
			store, ok := ast.Unparen(init.Args[3]).(*ast.Ident)
			if !ok || store.Obj == nil {
				return false
			}
			binding, ok := store.Obj.Decl.(*ast.AssignStmt)
			if !ok || binding.Tok != token.DEFINE || len(binding.Lhs) != 1 || len(binding.Rhs) != 1 {
				return false
			}
			create, ok := binding.Rhs[0].(*ast.CallExpr)
			if !ok || len(create.Args) != 1 {
				return false
			}
			factory, ok := create.Fun.(*ast.SelectorExpr)
			if !ok || factory.Sel.Name != "NewProviderCacheRepository" {
				return false
			}
			repo, ok := factory.X.(*ast.Ident)
			if !ok || repo.Obj != nil || !strings.HasSuffix(imports[repo.Name], "/internal/persistence") {
				return false
			}
			for node := range ast.Preorder(fn.Body) {
				if node.Pos() >= init.Pos() {
					break
				}
				if use, ok := node.(*ast.Ident); ok && use.Obj == store.Obj && use != binding.Lhs[0] {
					return false
				}
			}
		}
		var factoryArg ast.Expr
		for node := range ast.Preorder(fn.Body) {
			if node.Pos() >= call.Pos() {
				break
			}
			if binding, ok := node.(*ast.AssignStmt); ok && shared && binding.Tok == token.DEFINE && len(binding.Rhs) == 1 && len(binding.Lhs) == 1 {
				if factory, ok := binding.Rhs[0].(*ast.CallExpr); ok && symbol(factory.Fun) == "NewProviderFactory" && len(factory.Args) == 5 {
					sel, ok := factory.Fun.(*ast.SelectorExpr)
					if !ok || symbol(binding.Lhs[0]) == "_" {
						return false
					}
					service, ok := sel.X.(*ast.Ident)
					if !ok || service.Obj != nil || !strings.HasSuffix(imports[service.Name], "/internal/service") {
						return false
					}
					factoryArg = ast.Unparen(factory.Args[3])
				}
			}
			if use, ok := node.(*ast.Ident); ok && use.Obj == id.Obj && use != decl.Lhs[0] && use != id && use != factoryArg {
				return false
			}
		}
		if shared {
			use, ok := factoryArg.(*ast.Ident)
			if !ok || use.Obj != id.Obj {
				return false
			}
		}
		arg = init.Args[0]
	}
	return true
}

func boundValue(stack []ast.Node, expr ast.Expr) bool {
	if len(stack) == 0 {
		return false
	}
	switch p := stack[len(stack)-1].(type) {
	case *ast.AssignStmt:
		return slices.Contains(p.Rhs, expr)
	case *ast.ValueSpec:
		return slices.Contains(p.Values, expr)
	case *ast.ReturnStmt:
		return slices.Contains(p.Results, expr)
	case *ast.SendStmt:
		return p.Value == expr
	}
	return false
}

func hasFetch(body *ast.BlockStmt) bool {
	for node := range ast.Preorder(body) {
		if call, ok := node.(*ast.CallExpr); ok && strings.HasPrefix(symbol(call.Fun), "fetchProviderResponse") {
			return true
		}
	}
	return false
}

func inFetchCallback(stack []ast.Node) bool {
	var callback *ast.FuncLit
	for i, node := range stack {
		lit, ok := node.(*ast.FuncLit)
		if !ok || i == 0 {
			continue
		}
		if callback != nil {
			return false
		}
		if parent, ok := stack[i-1].(*ast.CallExpr); ok && strings.HasPrefix(symbol(parent.Fun), "fetchProviderResponse") {
			at := 5
			if symbol(parent.Fun) == "fetchProviderResponse" {
				at = 3
			}
			if len(parent.Args) > at && parent.Args[at] == lit {
				callback = lit
			}
		}
	}
	return callback != nil
}

// A provider callback must use its own context parameter. Checking the
// spelling "ctx" would miss shadowing and captures of the outer context.
func checkContext(call *ast.CallExpr, stack []ast.Node, imports map[string]string) error {
	name := symbol(call.Fun)
	fetch := strings.HasPrefix(name, "fetchProviderResponse")
	dispatch := name == "request" && ownerName(stack) == "fetchProviderResponsePinnedWithMode"
	lit := enclosing[*ast.FuncLit](stack)
	callback := inFetchCallback(stack)
	if !fetch && !dispatch && !callback {
		return nil
	}
	fn := enclosing[*ast.FuncDecl](stack)
	if fn == nil {
		return fmt.Errorf("unowned fetch")
	}
	body, params := fn.Body, fn.Type.Params
	index := 0
	if callback {
		body, params = lit.Body, lit.Type.Params
	} else if strings.HasPrefix(fn.Name.Name, "fetchProviderResponse") {
		index = 1
	}
	if len(params.List) <= index || len(params.List[index].Names) != 1 {
		return fmt.Errorf("missing delivery context")
	}
	root := params.List[index].Names[0].Obj
	if root == nil {
		return fmt.Errorf("unresolved context")
	}
	arg := 0
	if fetch {
		arg = 1
		at := 5
		if name == "fetchProviderResponse" {
			at = 3
		}
		if len(call.Args) <= at {
			return fmt.Errorf("missing provider callback")
		}
		switch cb := call.Args[at].(type) {
		case *ast.FuncLit:
			if len(cb.Type.Params.List) < 2 || symbol(cb.Type.Params.List[0].Type) != "Context" {
				return fmt.Errorf("missing callback context")
			}
		case *ast.Ident:
			// The outer unpinned adapter has fewer arguments than its callee.
			slot := 5
			if fn.Name.Name == "fetchProviderResponse" {
				slot = 3
			}
			if !strings.HasPrefix(fn.Name.Name, "fetchProviderResponse") || len(params.List) <= slot || cb.Name != "request" || cb.Obj == nil || cb.Obj.Decl != params.List[slot] {
				return fmt.Errorf("unclassified provider callback")
			}
		default:
			return fmt.Errorf("unclassified provider callback")
		}
	}
	if len(call.Args) <= arg {
		return fmt.Errorf("missing context argument")
	}
	derived := map[*ast.Object]bool{root: true}
	trusted := func(x ast.Expr) bool {
		id, ok := ast.Unparen(x).(*ast.Ident)
		return ok && derived[id.Obj]
	}
	for node := range ast.Preorder(body) {
		if node.Pos() >= call.Pos() {
			break
		}
		if loop, ok := node.(*ast.RangeStmt); ok {
			for _, lhs := range []ast.Expr{loop.Key, loop.Value} {
				if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && derived[id.Obj] {
					return fmt.Errorf("delivery context reassigned by range")
				}
			}
		}
		assign, ok := node.(*ast.AssignStmt)
		if !ok {
			continue
		}
		for i, lhs := range assign.Lhs {
			id, ok := ast.Unparen(lhs).(*ast.Ident)
			if !ok || id.Obj == nil {
				continue
			}
			valid := false
			if i == 0 && len(assign.Rhs) == 1 {
				if wrap, ok := assign.Rhs[0].(*ast.CallExpr); ok && len(wrap.Args) > 0 && trusted(wrap.Args[0]) {
					if sel, ok := wrap.Fun.(*ast.SelectorExpr); ok {
						if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Obj == nil {
							p := imports[pkg.Name]
							switch sel.Sel.Name {
							case "WithTimeout", "WithDeadline":
								valid = p == "context"
							case "WithMusicBrainzTickets":
								valid = strings.HasSuffix(p, "/internal/persistence")
							case "WithRequestLimits", "WithTicketReservation":
								valid = strings.HasSuffix(p, "/"+mb)
							}
						}
					}
				}
			}
			if derived[id.Obj] && !valid {
				return fmt.Errorf("delivery context reassigned")
			}
			if valid {
				derived[id.Obj] = true
			}
		}
	}
	if !trusted(call.Args[arg]) {
		return fmt.Errorf("unverified context passed to %s", name)
	}
	return nil
}

// Small in-process fixtures exercise the checker without loading Go packages.
func examples(names map[string]bool) error {
	const header = "package fixture\nimport alias \"example/internal/integrations/musicbrainz\"\nimport c \"context\"\nimport persistence \"example/internal/persistence\"\nimport service \"example/internal/service\"\n"
	const setup = "func configure(){providerCache:=persistence.NewProviderCacheRepository(db);shared:=alias.NewCatalogHTTPClientWithCooldown(gate,pool,check,providerCache);checker:=alias.NewClientWithHTTPClient(shared); factory:=service.NewProviderFactory(r,gate,pool,shared,ac); use(factory);"
	const field = "func forward(){"
	const callback = "func allowed(ctx c.Context){ fetchProviderResponse(s,ctx,key,func(inner c.Context,p *alias.Provider){"
	const end = "})}"
	want := inventory{"service allowed": {"fetchProviderResponse", "LookupRelease"}}
	forward := inventory{}
	const adapter = "func fetchProviderResponse(s S, ctx c.Context, key string, request F){ fetchProviderResponsePinned(s,ctx,cfg,source,key,request) }"
	if err := forward.collect("service", "forward.go", []byte(header+adapter), names); err != nil {
		return err
	}
	if err := forward.compare(inventory{"service fetchProviderResponse": {"fetchProviderResponsePinned"}}); err != nil {
		return err
	}
	for _, example := range []struct {
		body    string
		allowed bool
	}{
		{callback + "p.LookupRelease(inner,id)" + end, true},
		{callback + "bounded, cancel := c.WithTimeout(inner,d); defer cancel(); p.LookupRelease(bounded,id)" + end, true},
		{callback + "p.LookupRelease(ctx,id)" + end, false},
		{callback + "func(other c.Context){p.LookupRelease(other,id)}(c.Background())" + end, false},
		{callback + "});p.LookupRelease(ctx,id)}", false},
		{callback + "inner=c.TODO(); p.LookupRelease(inner,id)" + end, false},
		{callback + "(inner)=c.Background(); p.LookupRelease(inner,id)" + end, false},
		{callback + "for _,inner=range list{};p.LookupRelease(inner,id)" + end, false},
		{callback + "p.LookupRelease(c.Background(),id)" + end, false},
		{callback + "p.LookupRelease(inner,id);p.LookupRelease(inner,id)" + end, false},
		{"func bypass(){f:=(*alias.Provider).LookupRelease;f(p,ctx,id)}", false},
		{"func bypass(){pass(p.LookupRelease)}", false},
		{"func bypass(){pass(p.Candidates)}", false},
		{"func bypass(){pass([]F{p.Search})}", false},
		{"func bypass(){ch <- p.Search}", false},
		{"func bypass(){pass(Callbacks{F:p.Discography})}", false},
		{"func bypass(){transport:=p.Transport;pass(transport.Lookup)}", false},
		{"func bypass(){pass((*Reader).Search)}", false},
		{"func bypass(){pass((p.Discography))}", false},
		{field + "bind(cache,client.Lookup)}", true},
		{field + "bind(cache,other.Lookup)}", false},
		{field + "bind(client.Lookup,cache)}", false},
		{field + "pass(cache,client.Lookup)}", false},
		{setup + "service.NewSetup(store,r,p,i,checker)}", true},
		{strings.Replace(setup, "check,providerCache", "check,nil", 1) + "service.NewSetup(store,r,p,i,checker)}", false},
		{strings.Replace(setup, "shared:=", "providerCache=nil;shared:=", 1) + "service.NewSetup(store,r,p,i,checker)}", false},
		{setup + "service.NewSetup(store,r,p,i,nil)}", false},
		{setup + "checker=nil; service.NewSetup(store,r,p,i,checker)}", false},
		{strings.Replace(setup, "service.NewProviderFactory", "other.NewProviderFactory", 1) + "service.NewSetup(store,r,p,i,checker)}", false},
		{strings.Replace(setup, "pool,shared", "pool,other", 1) + "service.NewSetup(store,r,p,i,checker)}", false},
		{strings.Replace(setup, "(shared)", "(nil)", 1) + "service.NewSetup(store,r,p,i,checker)}", false},
		{"func bypass(){f:=p.Candidates; f(ctx)}", false},
		{"func bypass(){t:=p.Transport; f:=t.Lookup; f(ctx)}", false},
		{"func bypass(p Reader){p.LookupRelease(ctx,id)}", false},
		{"type Reader interface{LookupRelease(c.Context,string)}", false},
		{"func apply(){x.PreviewTrial(ctx)}", false},
	} {
		got := inventory{}
		err := got.collect("service", "fixture.go", []byte(header+example.body), names)
		allowed := inventory{}
		switch {
		case strings.HasPrefix(example.body, callback):
			allowed = want
		case strings.HasPrefix(example.body, field):
			allowed["service forward"] = []string{"&Lookup:client:bind:1"}
		case strings.HasPrefix(example.body, "func configure()"):
			allowed["service configure"] = []string{"NewSetup", "NewCatalogHTTPClientWithCooldown", "NewClientWithHTTPClient", "NewProviderFactory"}
		}
		if (err == nil && got.compare(allowed) == nil) != example.allowed {
			return fmt.Errorf("entry point fixture %q: %v, %v", example.body, got, err)
		}
	}
	return nil
}
