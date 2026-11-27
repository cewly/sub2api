package service

import (
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/klauspost/compress/zstd"
)

// Fingerprint detector and reference data are ported from Ikaleio/lm-detector
// (derived from xqy2006/ModelTrace, MIT licensed; see modeltrace_LICENSE)
// at commit 6530eeea79bb3794bd7b0e9f1b1c180921c924b3.
const (
	modelTraceFallbackCommit = "6530eeea79bb3794bd7b0e9f1b1c180921c924b3"
	modelTraceDetectorSchema = "shared-detector-v2"
	modelTraceValueMin       = 1
	modelTraceDimension      = 355
	modelTraceAlpha          = 0.5
)

var (
	ErrModelTraceInsufficientNumbers = errors.New("insufficient_numbers")
	ErrModelTraceNotModelSequence    = errors.New("not_model_sequence")
	errModelTraceNonFiniteRanking    = errors.New("non-finite ranking")
)

//go:embed modeltrace_shared_detector.bin.zst
var embeddedModelTraceDetectorZstd []byte

//go:embed modeltrace_bank_models.json
var embeddedModelTraceBankModels []byte

type modelTraceModel struct {
	ID            string   `json:"id"`
	DisplayName   string   `json:"display_name"`
	Family        string   `json:"family"`
	FamilyName    string   `json:"family_name"`
	ResponseCount float64  `json:"response_count"`
	Aliases       []string `json:"aliases,omitempty"`
}

type modelTraceBankManifest struct {
	SourceRepo   string            `json:"source_repo"`
	SourceCommit string            `json:"source_commit"`
	BuiltAt      string            `json:"built_at"`
	Models       []modelTraceModel `json:"models"`
}

type modelTraceMeanScale struct {
	mean  []float64
	scale []float64
}

type modelTraceFeatureBank struct {
	featureMean          []float64
	featureScale         []float64
	nuisanceBasis        [][]float64
	centroids            [][]float64
	environmentCentroids [][][]float64
}

type modelTracePositionalHead struct {
	params  []modelTraceMeanScale
	weights [][]float64
	bias    []float64
}

type modelTraceCalibrationHead struct {
	Schema  string  `json:"schema"`
	Method  string  `json:"method"`
	Tau     float64 `json:"tau"`
	Binding *struct {
		BaseSHA256      string   `json:"base_sha256"`
		ReferenceSHA256 string   `json:"reference_sha256"`
		ModelIDs        []string `json:"model_ids"`
	} `json:"binding"`
	CalibrationRun string `json:"calibration_run"`
}

type modelTraceDetector struct {
	schema                string
	baseSHA256            string
	sourceReferenceSHA256 string
	bankBuiltAt           string
	modelIDs              []string
	responseCounts        []float64
	calibrationSHA256     *string
	calibration           *modelTraceCalibrationHead

	headParams      []modelTraceMeanScale
	fullParams      []modelTraceMeanScale
	ldaWeights      [][]float64
	ldaBias         []float64
	references      [][][]float64
	referenceNorms  [][]float64
	hellinger       modelTraceFeatureBank
	orderedBlocks   modelTraceFeatureBank
	blendFrequency  float64
	blendPositional float64
	positional      modelTracePositionalHead
}

type modelTraceBank struct {
	manifest         *modelTraceBankManifest
	detector         *modelTraceDetector
	modelByID        map[string]modelTraceModel
	canonicalByAlias map[string]string
}

type ModelTracePrediction struct {
	Model       string
	DisplayName string
	Probability float64
	ParsedCount int
}

type ModelTraceOutput struct {
	Text          string
	ExpectedCount int
}

type modelTraceVersion struct {
	bank   *modelTraceBank
	commit string
}

var modelTraceActive atomic.Pointer[modelTraceVersion]

var modelTraceFallback = sync.OnceValues(func() (*modelTraceBank, error) {
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	detectorBytes, err := decoder.DecodeAll(embeddedModelTraceDetectorZstd, nil)
	if err != nil {
		return nil, err
	}
	return parseModelTraceBank(embeddedModelTraceBankModels, detectorBytes)
})

type modelTraceF32Ref struct {
	offset int
	n      int
	empty  bool
}

func (r *modelTraceF32Ref) UnmarshalJSON(data []byte) error {
	var plain []float64
	if json.Unmarshal(data, &plain) == nil {
		if len(plain) > 0 {
			return errors.New("unencoded float array")
		}
		r.empty = true
		return nil
	}
	var ref struct {
		Offset *int `json:"$f32"`
		N      int  `json:"n"`
	}
	if err := json.Unmarshal(data, &ref); err != nil {
		return err
	}
	if ref.Offset == nil || *ref.Offset < 0 || ref.N < 0 {
		return errors.New("invalid float reference")
	}
	r.offset, r.n = *ref.Offset, ref.N
	return nil
}

type modelTraceRawMeanScale struct {
	Mean  modelTraceF32Ref `json:"mean"`
	Scale modelTraceF32Ref `json:"scale"`
}

type modelTraceRawFeatureBank struct {
	FeatureMean          modelTraceF32Ref     `json:"feature_mean"`
	FeatureScale         modelTraceF32Ref     `json:"feature_scale"`
	NuisanceBasis        []modelTraceF32Ref   `json:"nuisance_basis"`
	Centroids            []modelTraceF32Ref   `json:"centroids"`
	EnvironmentCentroids [][]modelTraceF32Ref `json:"environment_centroids"`
}

type modelTraceRawDetectorHeader struct {
	Schema                string                     `json:"schema"`
	BaseSHA256            string                     `json:"base_sha256"`
	SourceReferenceSHA256 string                     `json:"source_reference_sha256"`
	BankBuiltAt           string                     `json:"bank_built_at"`
	ModelIDs              []string                   `json:"model_ids"`
	ResponseCounts        modelTraceF32Ref           `json:"response_counts"`
	CalibrationSHA256     *string                    `json:"calibration_sha256"`
	Calibration           *modelTraceCalibrationHead `json:"calibration"`
	Ranker                struct {
		HeadParams []modelTraceRawMeanScale `json:"head_params"`
		FullParams []modelTraceRawMeanScale `json:"full_params"`
		LDAWeights []modelTraceF32Ref       `json:"lda_weights"`
		LDABias    modelTraceF32Ref         `json:"lda_bias"`
		References [][]modelTraceF32Ref     `json:"references"`
		Bank       struct {
			Hellinger     modelTraceRawFeatureBank `json:"hellinger"`
			OrderedBlocks modelTraceRawFeatureBank `json:"ordered_blocks"`
		} `json:"bank"`
		Blend struct {
			Frequency  float64 `json:"frequency"`
			Positional float64 `json:"positional"`
		} `json:"blend"`
		Positional struct {
			Params  []modelTraceRawMeanScale `json:"params"`
			Weights []modelTraceF32Ref       `json:"weights"`
			Bias    modelTraceF32Ref         `json:"bias"`
		} `json:"positional"`
	} `json:"ranker"`
}

type modelTraceFloatTable struct {
	floats []float64
	err    error
}

func (t *modelTraceFloatTable) vec(r modelTraceF32Ref) []float64 {
	if r.empty {
		return []float64{}
	}
	if r.offset+r.n > len(t.floats) {
		t.err = errors.New("float reference out of range")
		return nil
	}
	return t.floats[r.offset : r.offset+r.n : r.offset+r.n]
}

func (t *modelTraceFloatTable) mat(refs []modelTraceF32Ref) [][]float64 {
	out := make([][]float64, len(refs))
	for i, r := range refs {
		out[i] = t.vec(r)
	}
	return out
}

func (t *modelTraceFloatTable) mats(refs [][]modelTraceF32Ref) [][][]float64 {
	out := make([][][]float64, len(refs))
	for i, r := range refs {
		out[i] = t.mat(r)
	}
	return out
}

func (t *modelTraceFloatTable) params(raw []modelTraceRawMeanScale) []modelTraceMeanScale {
	out := make([]modelTraceMeanScale, len(raw))
	for i, p := range raw {
		out[i] = modelTraceMeanScale{mean: t.vec(p.Mean), scale: t.vec(p.Scale)}
	}
	return out
}

func (t *modelTraceFloatTable) bank(raw *modelTraceRawFeatureBank) modelTraceFeatureBank {
	return modelTraceFeatureBank{
		featureMean:          t.vec(raw.FeatureMean),
		featureScale:         t.vec(raw.FeatureScale),
		nuisanceBasis:        t.mat(raw.NuisanceBasis),
		centroids:            t.mat(raw.Centroids),
		environmentCentroids: t.mats(raw.EnvironmentCentroids),
	}
}

func decodeModelTraceDetector(data []byte) (*modelTraceDetector, error) {
	if len(data) < 4 {
		return nil, errors.New("truncated ModelTrace detector")
	}
	headerLength := int(binary.LittleEndian.Uint32(data))
	start := (4 + headerLength + 3) / 4 * 4
	if headerLength <= 0 || start > len(data) || (len(data)-start)%4 != 0 {
		return nil, errors.New("truncated ModelTrace detector")
	}
	count := (len(data) - start) / 4
	planes := data[start:]
	floats := make([]float64, count)
	for i := range floats {
		bits := uint32(planes[i]) | uint32(planes[count+i])<<8 | uint32(planes[2*count+i])<<16 | uint32(planes[3*count+i])<<24
		floats[i] = float64(math.Float32frombits(bits))
	}
	var raw modelTraceRawDetectorHeader
	if err := json.Unmarshal(data[4:4+headerLength], &raw); err != nil {
		return nil, err
	}
	t := &modelTraceFloatTable{floats: floats}
	r := &raw.Ranker
	d := &modelTraceDetector{
		schema:                raw.Schema,
		baseSHA256:            raw.BaseSHA256,
		sourceReferenceSHA256: raw.SourceReferenceSHA256,
		bankBuiltAt:           raw.BankBuiltAt,
		modelIDs:              raw.ModelIDs,
		responseCounts:        t.vec(raw.ResponseCounts),
		calibrationSHA256:     raw.CalibrationSHA256,
		calibration:           raw.Calibration,
		headParams:            t.params(r.HeadParams),
		fullParams:            t.params(r.FullParams),
		ldaWeights:            t.mat(r.LDAWeights),
		ldaBias:               t.vec(r.LDABias),
		references:            t.mats(r.References),
		hellinger:             t.bank(&r.Bank.Hellinger),
		orderedBlocks:         t.bank(&r.Bank.OrderedBlocks),
		blendFrequency:        r.Blend.Frequency,
		blendPositional:       r.Blend.Positional,
		positional: modelTracePositionalHead{
			params:  t.params(r.Positional.Params),
			weights: t.mat(r.Positional.Weights),
			bias:    t.vec(r.Positional.Bias),
		},
	}
	if t.err != nil {
		return nil, t.err
	}
	d.referenceNorms = make([][]float64, len(d.references))
	for m, rows := range d.references {
		norms := make([]float64, len(rows))
		for i, row := range rows {
			norms[i] = modelTraceDot(row, row)
		}
		d.referenceNorms[m] = norms
	}
	return d, nil
}

func validateModelTraceScales(scales []float64) bool {
	for _, s := range scales {
		if s <= 0 || math.IsNaN(s) || math.IsInf(s, 0) {
			return false
		}
	}
	return true
}

func parseModelTraceBank(manifestData, detectorData []byte) (*modelTraceBank, error) {
	var manifest modelTraceBankManifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return nil, err
	}
	if len(manifest.Models) == 0 || manifest.BuiltAt == "" {
		return nil, errors.New("invalid ModelTrace bank manifest")
	}
	det, err := decodeModelTraceDetector(detectorData)
	if err != nil {
		return nil, err
	}
	if det.schema != modelTraceDetectorSchema || manifest.BuiltAt != det.bankBuiltAt ||
		len(manifest.Models) != len(det.modelIDs) || len(det.responseCounts) != len(det.modelIDs) {
		return nil, errors.New("ModelTrace bank manifest does not match detector")
	}
	modelCount := len(manifest.Models)
	if len(det.headParams) != 2 || len(det.fullParams) != 2 || len(det.positional.params) != 4 ||
		len(det.ldaWeights) != modelCount || len(det.ldaBias) != modelCount ||
		len(det.references) != modelCount || len(det.positional.weights) != modelCount || len(det.positional.bias) != modelCount ||
		len(det.hellinger.centroids) != modelCount || len(det.orderedBlocks.centroids) != modelCount ||
		len(det.hellinger.featureMean) != modelTraceDimension || len(det.hellinger.featureScale) != modelTraceDimension ||
		len(det.orderedBlocks.featureMean) != 74 || len(det.orderedBlocks.featureScale) != 74 ||
		!validateModelTraceScales(det.hellinger.featureScale) || !validateModelTraceScales(det.orderedBlocks.featureScale) {
		return nil, errors.New("invalid ModelTrace detector dimensions")
	}
	for _, group := range [][]modelTraceMeanScale{det.headParams, det.fullParams, det.positional.params} {
		for _, p := range group {
			if len(p.mean) == 0 || len(p.mean) != len(p.scale) || !validateModelTraceScales(p.scale) {
				return nil, errors.New("invalid ModelTrace normalization parameters")
			}
		}
	}
	modelByID := make(map[string]modelTraceModel, modelCount)
	canonicalByAlias := make(map[string]string, modelCount+4)
	for i := range manifest.Models {
		m := manifest.Models[i]
		if m.ID == "" || m.ID != det.modelIDs[i] || m.ResponseCount != det.responseCounts[i] {
			return nil, errors.New("invalid ModelTrace model order")
		}
		if m.DisplayName == "" {
			m.DisplayName = m.ID
			manifest.Models[i].DisplayName = m.ID
		}
		modelByID[m.ID] = m
		canonicalByAlias[m.ID] = m.ID
		for _, alias := range m.Aliases {
			if alias != "" {
				canonicalByAlias[alias] = m.ID
			}
		}
	}
	return &modelTraceBank{
		manifest:         &manifest,
		detector:         det,
		modelByID:        modelByID,
		canonicalByAlias: canonicalByAlias,
	}, nil
}

func parseGPTVersionRank(model string) (major, minor, variant int, ok bool) {
	version := strings.TrimPrefix(model, "gpt-")
	if version == model {
		return 0, 0, 0, false
	}
	verPart, suffix, hasSuffix := strings.Cut(version, "-")
	majorText, minorText, hasMinor := strings.Cut(verPart, ".")
	maj, err := strconv.Atoi(majorText)
	if err != nil {
		return 0, 0, 0, false
	}
	minVer := 0
	if hasMinor {
		minVer, err = strconv.Atoi(minorText)
		if err != nil {
			return 0, 0, 0, false
		}
	}
	// Prefer flagship variants in a stable, predictable order within the same generation.
	variantOrder := map[string]int{
		"sol":   4,
		"astra": 3,
		"terra": 2,
		"luna":  1,
	}
	if hasSuffix {
		variant = variantOrder[suffix]
	}
	return maj, minVer, variant, true
}

// ModelTraceGPTModels returns the Codex-servable GPT models backed by the active fingerprint bank.
func ModelTraceGPTModels() ([]string, error) {
	snapshot, err := currentModelTraceBank()
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, 16)
	models := make([]string, 0, 16)
	addCandidate := func(candidate string) {
		if candidate == "" {
			return
		}
		if _, exists := seen[candidate]; exists {
			return
		}
		if codexModelMap[candidate] != candidate {
			return
		}
		seen[candidate] = struct{}{}
		models = append(models, candidate)
	}
	for _, model := range snapshot.bank.manifest.Models {
		if model.Family != "gpt" {
			continue
		}
		addCandidate(model.ID)
		for _, alias := range model.Aliases {
			addCandidate(alias)
		}
	}
	sort.Slice(models, func(i, j int) bool {
		majI, minI, varI, okI := parseGPTVersionRank(models[i])
		majJ, minJ, varJ, okJ := parseGPTVersionRank(models[j])
		if okI != okJ {
			return okI
		}
		if majI != majJ {
			return majI > majJ
		}
		if minI != minJ {
			return minI > minJ
		}
		if varI != varJ {
			return varI > varJ
		}
		return models[i] < models[j]
	})
	return models, nil
}

// ModelTraceMatchesTarget reports whether predictedModel matches requestedModel,
// accounting for shared fingerprint identities (for example gpt-6-astra and gpt-6.1-sol).
func ModelTraceMatchesTarget(requestedModel, predictedModel string) bool {
	if requestedModel == "" || predictedModel == "" {
		return false
	}
	if requestedModel == predictedModel {
		return true
	}
	snapshot, err := currentModelTraceBank()
	if err != nil {
		return false
	}
	canonical, ok := snapshot.bank.canonicalByAlias[requestedModel]
	return ok && canonical == predictedModel
}

func modelTraceKnownGPTModel(model string) bool {
	models, err := ModelTraceGPTModels()
	if err != nil {
		return false
	}
	for _, known := range models {
		if known == model {
			return true
		}
	}
	return false
}

func codexTicketEligibleModel(model string) bool {
	version := strings.TrimPrefix(model, "gpt-")
	if version == model {
		return false
	}
	majorText, remainder, _ := strings.Cut(version, ".")
	major, err := strconv.Atoi(strings.SplitN(majorText, "-", 2)[0])
	if err != nil {
		return false
	}
	if major != 5 {
		return major > 5
	}
	minor, err := strconv.Atoi(strings.SplitN(remainder, "-", 2)[0])
	return err == nil && minor >= 6
}

func ModelTraceTicketModels() ([]string, error) {
	models, err := ModelTraceGPTModels()
	if err != nil {
		return nil, err
	}
	eligible := make([]string, 0, len(models))
	for _, model := range models {
		if codexTicketEligibleModel(model) {
			eligible = append(eligible, model)
		}
	}
	return eligible, nil
}

func modelTraceIsDigit(c byte) bool { return c >= '0' && c <= '9' }

func modelTraceNumberValue(digits string) (int, bool) {
	digits = strings.TrimLeft(digits, "0")
	if digits == "" || len(digits) > 3 {
		return 0, false
	}
	v, err := strconv.Atoi(digits)
	return v, err == nil && v >= modelTraceValueMin && v <= modelTraceDimension
}

func modelTraceHasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// modelTraceParseNumbers returns the numbers 1..355 from the longest digit run in text;
// Unicode letters between numbers split runs.
func modelTraceParseNumbers(text string) []int {
	var best, current []int
	previousEnd := 0
	for i := 0; i < len(text); {
		if !modelTraceIsDigit(text[i]) {
			i++
			continue
		}
		start := i
		for i < len(text) && modelTraceIsDigit(text[i]) {
			i++
		}
		if len(current) > 0 && modelTraceHasLetter(text[previousEnd:start]) {
			if len(current) > len(best) {
				best = current
			}
			current = nil
		}
		if v, ok := modelTraceNumberValue(text[start:i]); ok {
			current = append(current, v)
		}
		previousEnd = i
	}
	if len(current) > len(best) {
		best = current
	}
	return best
}

func modelTraceMinimumNumbers(expected int) int {
	minimum := 80
	if expected > 0 {
		minimum = max(minimum, int(math.Ceil(float64(expected)*0.55)))
	}
	return minimum
}

// Arithmetic helpers mirror lm-detector/sdk/go (float64(...) prevents FMA fusion
// so scores stay within 1e-9 of the JS/Go reference detector).
func modelTraceDot(a, b []float64) float64 {
	s := 0.0
	for i, x := range a {
		s += float64(x * b[i])
	}
	return s
}

func modelTraceMean(a []float64) float64 {
	s := 0.0
	for _, x := range a {
		s += x
	}
	return s / float64(len(a))
}

func modelTraceNormalize(a []float64) []float64 {
	n := math.Max(math.Sqrt(modelTraceDot(a, a)), 1e-12)
	out := make([]float64, len(a))
	for i, x := range a {
		out[i] = x / n
	}
	return out
}

func modelTraceZScore(a []float64) []float64 {
	m := modelTraceMean(a)
	variance := 0.0
	for _, x := range a {
		variance += float64((x - m) * (x - m))
	}
	s := math.Max(math.Sqrt(variance/float64(len(a))), 1e-12)
	out := make([]float64, len(a))
	for i, x := range a {
		out[i] = (x - m) / s
	}
	return out
}

func modelTraceColumnMean(a [][]float64) []float64 {
	out := make([]float64, len(a[0]))
	for i := range out {
		s := 0.0
		for _, row := range a {
			s += row[i]
		}
		out[i] = s / float64(len(a))
	}
	return out
}

func modelTraceMedian(a []float64) float64 {
	v := slices.Clone(a)
	slices.Sort(v)
	i := len(v) / 2
	if len(v)%2 == 1 {
		return v[i]
	}
	return (v[i-1] + v[i]) / 2
}

func modelTraceCountNumbers(numbers []int) []float64 {
	counts := make([]float64, modelTraceDimension)
	for _, n := range numbers {
		counts[n-modelTraceValueMin]++
	}
	return counts
}

func modelTraceHellingerFeature(counts []float64) []float64 {
	total := 0.0
	for _, v := range counts {
		total += v
	}
	total += modelTraceAlpha * modelTraceDimension
	out := make([]float64, len(counts))
	for i, v := range counts {
		out[i] = math.Sqrt((v + modelTraceAlpha) / total)
	}
	return out
}

func modelTraceSplitIntoFour(values []int) [4][]int {
	base, remainder := len(values)/4, len(values)%4
	var chunks [4][]int
	start := 0
	for i := range 4 {
		size := base
		if i < remainder {
			size++
		}
		chunks[i] = values[start : start+size]
		start += size
	}
	return chunks
}

func modelTraceAppendSqrtShares(out, bins []float64) []float64 {
	total := 0.0
	for _, v := range bins {
		total += v
	}
	for _, v := range bins {
		out = append(out, math.Sqrt(v/total))
	}
	return out
}

func modelTraceOrderedBlockFeature(numbers []int) []float64 {
	out := make([]float64, 0, 4*16+10)
	var bins [16]float64
	for _, chunk := range modelTraceSplitIntoFour(numbers) {
		for i := range bins {
			bins[i] = 0.5
		}
		for _, v := range chunk {
			bins[min(15, int(math.Floor(float64(v-1)/355*16)))]++
		}
		out = modelTraceAppendSqrtShares(out, bins[:])
	}
	var last [10]float64
	for i := range last {
		last[i] = 0.5
	}
	for _, v := range numbers {
		last[v%10]++
	}
	return modelTraceAppendSqrtShares(out, last[:])
}

var (
	modelTraceBlockScales      = [2]float64{math.Sqrt(0.75), math.Sqrt(0.25)}
	modelTracePositionalScales = [4]float64{
		math.Sqrt(0.6), math.Sqrt(0.15), math.Sqrt(0.125), math.Sqrt(0.125),
	}
	modelTracePositionalCentres = func() [24]float64 {
		var c [24]float64
		for i := range c {
			c[i] = 1 + float64(i)*354/23
		}
		return c
	}()
	modelTraceLags = [...]int{1, 2, 3, 5, 8, 13, 21, 34}
)

func modelTraceBlocks(numbers []int) [2][]float64 {
	return [2][]float64{
		modelTraceHellingerFeature(modelTraceCountNumbers(numbers)),
		modelTraceOrderedBlockFeature(numbers),
	}
}

func modelTraceTransform(b [2][]float64, p []modelTraceMeanScale) []float64 {
	out := make([]float64, 0, len(b[0])+len(b[1]))
	for j, v := range b {
		scaled := make([]float64, len(v))
		for i, x := range v {
			scaled[i] = (x - p[j].mean[i]) / p[j].scale[i]
		}
		for _, x := range modelTraceNormalize(scaled) {
			out = append(out, x*modelTraceBlockScales[j])
		}
	}
	return out
}

func modelTraceCentered(v []float64, p *modelTraceFeatureBank) []float64 {
	out := make([]float64, len(v))
	for i, x := range v {
		out[i] = (x - p.featureMean[i]) / p.featureScale[i]
	}
	return out
}

// modelTraceSubtract projects out every basis row with coefficients computed on the original v.
func modelTraceSubtract(v []float64, basis [][]float64) []float64 {
	coefficients := make([]float64, len(basis))
	for j, row := range basis {
		coefficients[j] = modelTraceDot(v, row)
	}
	out := make([]float64, len(v))
	for i, x := range v {
		s := 0.0
		for j, row := range basis {
			s += float64(coefficients[j] * row[i])
		}
		out[i] = x - s
	}
	return out
}

func modelTraceNearest(x []float64, references [][]float64, norms, scratch []float64) float64 {
	xx := modelTraceDot(x, x)
	for i, r := range references {
		scratch[i] = math.Max(0, xx+norms[i]-2*modelTraceDot(x, r))
	}
	slices.Sort(scratch)
	k := min(7, len(scratch))
	s := 0.0
	for _, d := range scratch[:k] {
		s += d
	}
	return s / float64(k)
}

func modelTraceFraction(length int, test func(int) bool) float64 {
	hits := 0
	for i := range length {
		if test(i) {
			hits++
		}
	}
	return float64(hits) / float64(length)
}

func modelTracePositionKernel(x []int) []float64 {
	n := float64(len(x))
	out := make([]float64, 34*3)
	var features [34]float64
	for position, value := range x {
		t := (float64(position)+0.5)*2/n - 1
		basis := [3]float64{t, 0.5 * (float64(3*t*t) - 1), 0.5 * (float64(5*math.Pow(t, 3)) - float64(3*t))}
		v := float64(value)
		for k, centre := range modelTracePositionalCentres {
			d := (v - centre) / 20
			features[k] = math.Exp(-0.5 * (d * d))
		}
		for digit := range 10 {
			features[24+digit] = 0
			if digit == value%10 {
				features[24+digit] = 1
			}
		}
		for k, weight := range features {
			for j, b := range basis {
				out[k*3+j] += weight * b / n
			}
		}
	}
	return out
}

func modelTraceCentredTransitions(out []float64, symbols []int, bins int) []float64 {
	joint := make([]float64, bins*bins)
	for i := range joint {
		joint[i] = 0.5
	}
	total := float64(len(symbols)-1) + 0.5*float64(bins*bins)
	for i := 1; i < len(symbols); i++ {
		joint[symbols[i-1]*bins+symbols[i]]++
	}
	for i := range joint {
		joint[i] /= total
	}
	rows := make([]float64, bins)
	for a := range bins {
		s := 0.0
		for _, v := range joint[a*bins : a*bins+bins] {
			s += v
		}
		rows[a] = s
	}
	columns := make([]float64, bins)
	for b := range bins {
		s := 0.0
		for a := range bins {
			s += joint[a*bins+b]
		}
		columns[b] = s
	}
	for i, v := range joint {
		out = append(out, v-float64(rows[i/bins]*columns[i%bins]))
	}
	return out
}

func modelTraceSign(v int) int {
	switch {
	case v > 0:
		return 1
	case v < 0:
		return -1
	}
	return 0
}

func modelTraceAbs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func modelTracePopcount16(v uint16) int {
	c := 0
	for ; v != 0; v &= v - 1 {
		c++
	}
	return c
}

func modelTraceSequenceFeatures(x []int) []float64 {
	n := len(x)
	xf := make([]float64, n)
	for i, v := range x {
		xf[i] = float64(v)
	}
	m := modelTraceMean(xf)
	variance := 0.0
	for _, v := range xf {
		variance += float64((v - m) * (v - m))
	}
	sd := math.Max(math.Sqrt(variance/float64(n)), 1)
	s := make([]float64, n)
	for i, v := range xf {
		s[i] = (v - m) / sd
	}
	out := make([]float64, 0, len(modelTraceLags)*6+64+100+5+3)
	d := make([]int, n)
	for _, lag := range modelTraceLags {
		count := n - lag
		d := d[:count]
		for i := range d {
			d[i] = x[i+lag] - x[i]
		}
		products, absolute := 0.0, 0.0
		for i := range count {
			products += float64(s[i+lag] * s[i])
		}
		for _, v := range d {
			absolute += float64(modelTraceAbs(v))
		}
		out = append(out, products/float64(count), absolute/float64(count)/355,
			modelTraceFraction(count, func(i int) bool { return d[i] > 0 }),
			modelTraceFraction(count, func(i int) bool { return d[i] == 0 }),
			modelTraceFraction(count, func(i int) bool { return modelTraceAbs(d[i]) <= 5 }),
			modelTraceFraction(count, func(i int) bool { return modelTraceAbs(d[i]) <= 20 }))
	}
	symbols := make([]int, n)
	for i, v := range x {
		symbols[i] = min(7, (v-1)*8/355)
	}
	out = modelTraceCentredTransitions(out, symbols, 8)
	for i, v := range x {
		symbols[i] = v % 10
	}
	out = modelTraceCentredTransitions(out, symbols, 10)
	difference := d[:n-1]
	zStep := make([]float64, n-1)
	for i := range n - 1 {
		difference[i] = x[i+1] - x[i]
		zStep[i] = math.Abs(s[i+1] - s[i])
	}
	out = append(out,
		modelTraceFraction(n-2, func(i int) bool { return modelTraceSign(difference[i+1]) == modelTraceSign(difference[i]) }),
		modelTraceFraction(n-2, func(i int) bool { return difference[i+1] == difference[i] }),
		modelTraceFraction(n-1, func(i int) bool { return x[i]%10 == x[i+1]%10 }),
		modelTraceFraction(n-1, func(i int) bool { return zStep[i] > 1 }),
		modelTraceFraction(n-1, func(i int) bool { return zStep[i] > 2 }))
	for i, v := range x {
		symbols[i] = min(15, (v-1)*16/355)
	}
	for _, width := range [...]int{4, 8, 16} {
		sum := 0.0
		for i := 0; i+width <= n; i++ {
			var seen uint16
			for _, b := range symbols[i : i+width] {
				seen |= 1 << b
			}
			sum += float64(modelTracePopcount16(seen)) / float64(width)
		}
		out = append(out, sum/float64(n-width+1))
	}
	return out
}

func modelTracePositionalDecision(numbers []int, head *modelTracePositionalHead) []float64 {
	parts := [4][]float64{
		modelTraceHellingerFeature(modelTraceCountNumbers(numbers)),
		modelTraceOrderedBlockFeature(numbers),
		modelTracePositionKernel(numbers),
		modelTraceSequenceFeatures(numbers),
	}
	size := 0
	for _, block := range parts {
		size += len(block)
	}
	x := make([]float64, 0, size)
	for j, block := range parts {
		p := head.params[j]
		start := len(x)
		sumSquares := 0.0
		for i, v := range block {
			scaled := (v - p.mean[i]) / p.scale[i]
			sumSquares += float64(scaled * scaled)
			x = append(x, scaled)
		}
		length := math.Max(math.Sqrt(sumSquares), 1e-12)
		for i := start; i < len(x); i++ {
			x[i] = x[i] / length * modelTracePositionalScales[j]
		}
	}
	out := make([]float64, len(head.weights))
	for k, row := range head.weights {
		s := head.bias[k]
		for i, w := range row {
			s += float64(w * x[i])
		}
		out[k] = s
	}
	return out
}

func (d *modelTraceDetector) baseline(b [2][]float64) []float64 {
	h, o := &d.hellinger, &d.orderedBlocks
	hUnit := modelTraceNormalize(modelTraceSubtract(modelTraceCentered(b[0], h), h.nuisanceBasis))
	oCentered := modelTraceCentered(b[1], o)
	raw, projected := modelTraceNormalize(oCentered), modelTraceNormalize(modelTraceSubtract(oCentered, o.nuisanceBasis))
	n := len(o.centroids)
	marginal, templates, nuisance := make([]float64, len(h.centroids)), make([]float64, n), make([]float64, n)
	for i, row := range h.centroids {
		marginal[i] = modelTraceDot(hUnit, row)
	}
	for i, row := range o.centroids {
		best := math.Inf(-1)
		for _, rows := range o.environmentCentroids {
			best = math.Max(best, modelTraceDot(raw, rows[i]))
		}
		templates[i] = best
		nuisance[i] = modelTraceDot(projected, row)
	}
	tz, nz := modelTraceZScore(templates), modelTraceZScore(nuisance)
	mixed := make([]float64, n)
	for i := range mixed {
		mixed[i] = 0.5*tz[i] + 0.5*nz[i]
	}
	ordered, mz := modelTraceZScore(mixed), modelTraceZScore(marginal)
	out := make([]float64, len(mz))
	for i, v := range mz {
		out[i] = 0.5*v + 0.5*ordered[i]
	}
	return out
}

func (d *modelTraceDetector) rankNumbers(numbers [][]int) ([]float64, error) {
	full := make([][2][]float64, len(numbers))
	ax := make([][]float64, len(numbers))
	lda := make([][]float64, len(numbers))
	baselines := make([][]float64, len(numbers))
	positional := make([][]float64, len(numbers))
	for k, n := range numbers {
		full[k] = modelTraceBlocks(n)
		ax[k] = modelTraceTransform(full[k], d.fullParams)
		x := modelTraceTransform(modelTraceBlocks(n[:min(128, len(n))]), d.headParams)
		scores := make([]float64, len(d.ldaWeights))
		for i, row := range d.ldaWeights {
			scores[i] = modelTraceDot(row, x) + d.ldaBias[i]
		}
		lda[k] = modelTraceZScore(scores)
		baselines[k] = d.baseline(full[k])
		positional[k] = modelTraceZScore(modelTracePositionalDecision(n, &d.positional))
	}
	l := modelTraceZScore(modelTraceColumnMean(lda))
	near := make([]float64, len(d.references))
	distances := make([]float64, len(ax))
	var scratch []float64
	for m, ref := range d.references {
		scratch = slices.Grow(scratch[:0], len(ref))[:len(ref)]
		for k, x := range ax {
			distances[k] = -modelTraceNearest(x, ref, d.referenceNorms[m], scratch)
		}
		near[m] = modelTraceMedian(distances)
	}
	near = modelTraceZScore(near)
	base := modelTraceZScore(modelTraceColumnMean(baselines))
	frequency := make([]float64, len(l))
	for i, x := range l {
		frequency[i] = 0.5*x + 0.25*near[i] + 0.25*base[i]
	}
	frequency = modelTraceZScore(frequency)
	pos := modelTraceZScore(modelTraceColumnMean(positional))
	ranking := make([]float64, len(frequency))
	for i, x := range frequency {
		ranking[i] = float64(d.blendFrequency*x) + float64(d.blendPositional*pos[i])
		if math.IsNaN(ranking[i]) || math.IsInf(ranking[i], 0) {
			return nil, errModelTraceNonFiniteRanking
		}
	}
	return ranking, nil
}

func (d *modelTraceDetector) calibrate(ranking []float64) []float64 {
	head := d.calibration
	if head == nil || head.Binding == nil {
		return nil
	}
	b := head.Binding
	if head.Schema != "shared-confidence-v2" || head.Method != "ranking-temperature" ||
		math.IsNaN(head.Tau) || head.Tau < 0.001 || head.Tau > 1000 ||
		b.BaseSHA256 != d.baseSHA256 || b.ReferenceSHA256 != d.sourceReferenceSHA256 ||
		len(b.ModelIDs) != len(ranking) || len(ranking) != len(d.modelIDs) || !slices.Equal(b.ModelIDs, d.modelIDs) {
		return nil
	}
	logits := make([]float64, len(ranking))
	maximum := math.Inf(-1)
	for i, score := range ranking {
		logits[i] = head.Tau * score
		maximum = math.Max(maximum, logits[i])
	}
	sum := 0.0
	for i, v := range logits {
		logits[i] = math.Exp(v - maximum)
		sum += logits[i]
	}
	for i := range logits {
		logits[i] /= sum
	}
	return logits
}

// Sequence gate thresholds synced with lm-detector shared/shared-detector.ts (including GPT-6.2 lag 1..3 check).
var modelTraceSequenceLimits = struct {
	autocorrelation float64
	smallStepShare  float64
	nearbyPairShare float64
}{-0.23, 0.05, 0.07}

func modelTraceNearbyPairShare(numbers []int) float64 {
	closePairs, pairs := 0, 0
	for lag := 1; lag <= 3; lag++ {
		for i := lag; i < len(numbers); i++ {
			if modelTraceAbs(numbers[i]-numbers[i-lag]) <= 20 {
				closePairs++
			}
			pairs++
		}
	}
	if pairs == 0 {
		return 1
	}
	return float64(closePairs) / float64(pairs)
}

func modelTraceSequenceModelLike(numbers [][]int) bool {
	autocorrelations := make([]float64, len(numbers))
	smallSteps := make([]float64, len(numbers))
	nearbyPairs := make([]float64, len(numbers))
	for k, n := range numbers {
		nearbyPairs[k] = modelTraceNearbyPairShare(n)
		values := make([]float64, len(n))
		for i, v := range n {
			values[i] = float64(v)
		}
		m := modelTraceMean(values)
		variance := 0.0
		for _, x := range values {
			variance += float64((x - m) * (x - m))
		}
		variance /= float64(len(values))
		steps := len(n) - 1
		covariance, small := 0.0, 0.0
		for i := range steps {
			covariance += float64((values[i+1] - m) * (values[i] - m))
			if modelTraceAbs(n[i+1]-n[i]) <= 20 {
				small++
			}
		}
		autocorrelations[k] = 1
		if variance != 0 {
			autocorrelations[k] = covariance / float64(steps) / variance
		}
		smallSteps[k] = small / float64(steps)
	}
	return modelTraceMedian(autocorrelations) <= modelTraceSequenceLimits.autocorrelation ||
		modelTraceMedian(smallSteps) <= modelTraceSequenceLimits.smallStepShare ||
		modelTraceMedian(nearbyPairs) <= modelTraceSequenceLimits.nearbyPairShare
}

func ModelTracePredict(text string, expectedCount int) (ModelTracePrediction, error) {
	prediction, _, err := ModelTracePredictCommitted(text, expectedCount)
	return prediction, err
}

func ModelTracePredictCommitted(text string, expectedCount int) (ModelTracePrediction, string, error) {
	return ModelTracePredictRound([]ModelTraceOutput{{Text: text, ExpectedCount: expectedCount}})
}

// ModelTracePredictRound scores 1..3 outputs with the shared-detector-v2 ranker.
func ModelTracePredictRound(outputs []ModelTraceOutput) (ModelTracePrediction, string, error) {
	snapshot, err := currentModelTraceBank()
	if err != nil {
		return ModelTracePrediction{}, "", err
	}
	if len(outputs) == 0 || len(outputs) > 3 {
		return ModelTracePrediction{}, snapshot.commit, ErrModelTraceInsufficientNumbers
	}
	bank := snapshot.bank
	accepted := make([][]int, 0, len(outputs))
	totalParsed := 0
	for _, output := range outputs {
		numbers := modelTraceParseNumbers(output.Text)
		if len(outputs) == 1 {
			totalParsed = len(numbers)
		} else {
			totalParsed += len(numbers)
		}
		if len(numbers) < modelTraceMinimumNumbers(output.ExpectedCount) {
			continue
		}
		scored := numbers
		if output.ExpectedCount > 0 && len(scored) > output.ExpectedCount {
			scored = scored[:output.ExpectedCount]
		}
		accepted = append(accepted, scored)
	}
	if len(accepted) == 0 {
		return ModelTracePrediction{ParsedCount: totalParsed}, snapshot.commit, ErrModelTraceInsufficientNumbers
	}
	if !modelTraceSequenceModelLike(accepted) {
		return ModelTracePrediction{ParsedCount: totalParsed}, snapshot.commit, ErrModelTraceNotModelSequence
	}
	ranking, err := bank.detector.rankNumbers(accepted)
	if err != nil {
		return ModelTracePrediction{ParsedCount: totalParsed}, snapshot.commit, err
	}
	probabilities := bank.detector.calibrate(ranking)
	winner := 0
	for i := 1; i < len(ranking); i++ {
		if ranking[i] > ranking[winner] {
			winner = i
		}
	}
	winnerModel := bank.manifest.Models[winner]
	prob := 0.0
	if probabilities != nil {
		prob = probabilities[winner]
	}
	return ModelTracePrediction{
		Model:       winnerModel.ID,
		DisplayName: winnerModel.DisplayName,
		Probability: prob,
		ParsedCount: totalParsed,
	}, snapshot.commit, nil
}

func currentModelTraceBank() (*modelTraceVersion, error) {
	if active := modelTraceActive.Load(); active != nil {
		return active, nil
	}
	bank, err := modelTraceFallback()
	if err != nil {
		return nil, err
	}
	commit := bank.manifest.SourceCommit
	if commit == "" {
		commit = modelTraceFallbackCommit
	}
	return &modelTraceVersion{bank: bank, commit: commit}, nil
}

func ModelTraceBankCommit() string {
	snapshot, err := currentModelTraceBank()
	if err != nil {
		return ""
	}
	return snapshot.commit
}
