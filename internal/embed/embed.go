// Package embed runs all-MiniLM-L6-v2 (int8) inside the process. Embedding
// locally keeps the cache lookup at a few milliseconds, costs nothing, and
// means prompts never leave the gateway just to be looked up.
package embed

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"unicode"

	ort "github.com/yalue/onnxruntime_go"
	"golang.org/x/text/unicode/norm"

	"tomato/internal/core"
)

const (
	Dim       = 384
	maxTokens = 256
)

type Embedder struct {
	vocab map[string]int64
	sess  *ort.DynamicAdvancedSession
	mu    sync.Mutex
	memo  map[string][]float32
}

func New() (*Embedder, error) {
	dir := core.Env("ASSETS_DIR", "assets")
	f, err := os.Open(dir + "/vocab.txt")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	e := &Embedder{vocab: map[string]int64{}, memo: map[string][]float32{}}
	sc := bufio.NewScanner(f)
	for i := int64(0); sc.Scan(); i++ {
		e.vocab[sc.Text()] = i
	}
	ort.SetSharedLibraryPath(core.Env("ORT_LIB", "third_party/libonnxruntime.so"))
	if !ort.IsInitialized() {
		if err := ort.InitializeEnvironment(); err != nil {
			return nil, fmt.Errorf("onnxruntime: %w", err)
		}
	}
	opts, err := ort.NewSessionOptions()
	if err != nil {
		return nil, err
	}
	defer opts.Destroy()
	_ = opts.SetIntraOpNumThreads(1)
	_ = opts.SetInterOpNumThreads(1)
	_ = opts.SetCpuMemArena(false) // small, steady footprint matters more than malloc speed
	e.sess, err = ort.NewDynamicAdvancedSession(dir+"/minilm-int8.onnx",
		[]string{"input_ids", "attention_mask", "token_type_ids"}, []string{"last_hidden_state"}, opts)
	return e, err
}

// Embed returns a unit vector for text.
func (e *Embedder) Embed(text string) ([]float32, error) {
	ids := e.tokenize(text)
	n := int64(len(ids))
	mask := make([]int64, n)
	for i := range mask {
		mask[i] = 1
	}
	shape := ort.NewShape(1, n)
	a, err := ort.NewTensor(shape, ids)
	if err != nil {
		return nil, err
	}
	defer a.Destroy()
	b, err := ort.NewTensor(shape, mask)
	if err != nil {
		return nil, err
	}
	defer b.Destroy()
	c, err := ort.NewTensor(shape, make([]int64, n))
	if err != nil {
		return nil, err
	}
	defer c.Destroy()
	out := []ort.Value{nil}
	if err := e.sess.Run([]ort.Value{a, b, c}, out); err != nil {
		return nil, err
	}
	defer out[0].Destroy()
	h := out[0].(*ort.Tensor[float32]).GetData()
	v := make([]float32, Dim)
	for t := 0; t < int(n); t++ {
		for d := 0; d < Dim; d++ {
			v[d] += h[t*Dim+d]
		}
	}
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	s = math.Sqrt(s)
	for d := range v {
		v[d] = float32(float64(v[d]) / s)
	}
	return v, nil
}

// EmbedMemo caches vectors for short recurring strings such as single words and
// topic names.
func (e *Embedder) EmbedMemo(text string) ([]float32, error) {
	e.mu.Lock()
	v, ok := e.memo[text]
	e.mu.Unlock()
	if ok {
		return v, nil
	}
	v, err := e.Embed(text)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	if len(e.memo) > 5000 {
		e.memo = map[string][]float32{}
	}
	e.memo[text] = v
	e.mu.Unlock()
	return v, nil
}

func Cosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return float64(s)
}

// tokenize is BERT's uncased WordPiece.
func (e *Embedder) tokenize(text string) []int64 {
	ids := []int64{e.vocab["[CLS]"]}
	for _, w := range basicTokens(text) {
		if len(ids) >= maxTokens-1 {
			break
		}
		r := []rune(w)
		if len(r) > 100 {
			ids = append(ids, e.vocab["[UNK]"])
			continue
		}
		var piece []int64
		for start := 0; start < len(r); {
			end, found := len(r), int64(-1)
			for ; end > start; end-- {
				s := string(r[start:end])
				if start > 0 {
					s = "##" + s
				}
				if id, ok := e.vocab[s]; ok {
					found = id
					break
				}
			}
			if found < 0 {
				piece = []int64{e.vocab["[UNK]"]}
				break
			}
			piece = append(piece, found)
			start = end
		}
		ids = append(ids, piece...)
	}
	if len(ids) > maxTokens-1 {
		ids = ids[:maxTokens-1]
	}
	return append(ids, e.vocab["[SEP]"])
}

func basicTokens(s string) []string {
	var b strings.Builder
	for _, r := range norm.NFD.String(strings.ToLower(s)) {
		switch {
		case unicode.Is(unicode.Mn, r) || (unicode.IsControl(r) && !unicode.IsSpace(r)):
		case unicode.IsPunct(r) || unicode.IsSymbol(r) || (r >= 0x4E00 && r <= 0x9FFF):
			b.WriteRune(' ')
			b.WriteRune(r)
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.Fields(b.String())
}
