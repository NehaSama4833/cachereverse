// Command loadgen sends completion requests that share system prompts, the
// workload of the Routewise simulator, to a llama.cpp style server, and
// records what happened to each one as a JSON line.
//
// Arrivals are Poisson and do not wait for answers. The same seed gives the
// same requests at the same times, so policies can be compared like for like.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

var words = strings.Fields(`time year people way day man thing woman life child world school state
family student group country problem hand part place case week company system program question
work government number night point home water room mother area money story fact month lot right
study book eye job word business issue side kind head house service friend father power hour game
line end member law car city community name president team minute idea body information back parent
face level office door health person art war history party result change morning reason research
girl guy moment air teacher force education`)

type record struct {
	ID        int     `json:"id"`
	Prompt    int     `json:"prompt"`
	At        float64 `json:"at_s"`
	TTFT      float64 `json:"ttft_ms"`
	Total     float64 `json:"total_ms"`
	Status    int     `json:"status"`
	Backend   string  `json:"backend"`
	Matched   string  `json:"matched"`
	CacheN    int     `json:"cache_n"`
	PromptN   int     `json:"prompt_n"`
	Predicted int     `json:"predicted_n"`
	Error     string  `json:"error,omitempty"`
}

func sentence(rng *rand.Rand, n int) string {
	out := make([]string, n)
	for i := range out {
		out[i] = words[rng.IntN(len(words))]
	}
	return strings.Join(out, " ")
}

// send makes one streaming request. TTFT is when the first piece of generated
// text arrives.
func send(c *http.Client, url, prompt string, maxTokens int, r *record) {
	body, _ := json.Marshal(map[string]any{"prompt": prompt, "n_predict": maxTokens, "stream": true,
		"temperature": 0, "cache_prompt": true, "ignore_eos": true})
	start := time.Now()
	since := func() float64 { return float64(time.Since(start).Microseconds()) / 1000 }
	resp, err := c.Post(url+"/completion", "application/json", bytes.NewReader(body))
	if err != nil {
		r.Error = err.Error()
		return
	}
	defer resp.Body.Close()
	r.Status = resp.StatusCode
	r.Backend = resp.Header.Get("X-Cachereverse-Backend")
	r.Matched = resp.Header.Get("X-Cachereverse-Matched")
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		r.Error = string(msg)
		return
	}
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(make([]byte, 1<<20), 1<<20)
	finished := false
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok {
			continue
		}
		var ev struct {
			Stop    bool `json:"stop"`
			Timings *struct {
				CacheN     int `json:"cache_n"`
				PromptN    int `json:"prompt_n"`
				PredictedN int `json:"predicted_n"`
			} `json:"timings"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			r.Error = "bad event: " + err.Error()
			return
		}
		if r.TTFT == 0 {
			r.TTFT = since()
		}
		if ev.Stop && ev.Timings != nil {
			r.CacheN, r.PromptN, r.Predicted = ev.Timings.CacheN, ev.Timings.PromptN, ev.Timings.PredictedN
			finished = true
		}
	}
	r.Total = since()
	if err := lines.Err(); err != nil {
		r.Error = err.Error()
	} else if !finished {
		r.Error = "stream ended early"
	}
}

func main() {
	var (
		url       = flag.String("url", "http://127.0.0.1:8080", "server or router")
		rate      = flag.Float64("rate", 2, "requests per second")
		duration  = flag.Duration("duration", 60*time.Second, "how long to keep sending")
		prompts   = flag.Int("prompts", 8, "number of shared system prompts")
		zipf      = flag.Float64("zipf", 1.0, "popularity skew of the system prompts; 0 is uniform")
		system    = flag.Int("system-words", 300, "length of a system prompt")
		question  = flag.Int("question-words", 16, "length of the part unique to a request")
		maxTokens = flag.Int("max-tokens", 16, "tokens to generate")
		seed      = flag.Uint64("seed", 1, "workload seed")
		out       = flag.String("o", "", "output file (default standard output)")
	)
	flag.Parse()

	text := rand.New(rand.NewPCG(*seed, 1))
	systems := make([]string, *prompts)
	weights := make([]float64, *prompts)
	total := 0.0
	for i := range systems {
		systems[i] = fmt.Sprintf("Instructions %d: %s.", i, sentence(text, *system))
		weights[i] = 1 / math.Pow(float64(i+1), *zipf)
		total += weights[i]
	}
	arrivals := rand.New(rand.NewPCG(*seed, 2))

	f := os.Stdout
	if *out != "" {
		var err error
		if f, err = os.Create(*out); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
	}
	c := &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{MaxIdleConnsPerHost: 512}}
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		enc = json.NewEncoder(f)
	)
	start := time.Now()
	at := 0.0
	for id := 0; ; id++ {
		at += arrivals.ExpFloat64() / *rate
		if at >= duration.Seconds() {
			break
		}
		which, x := 0, arrivals.Float64()*total
		for which < *prompts-1 && x >= weights[which] {
			x -= weights[which]
			which++
		}
		prompt := systems[which] + " Question: " + sentence(arrivals, *question) + "? Answer:"
		time.Sleep(time.Until(start.Add(time.Duration(at * float64(time.Second)))))
		wg.Add(1)
		go func(r record) {
			defer wg.Done()
			send(c, *url, prompt, *maxTokens, &r)
			mu.Lock()
			defer mu.Unlock()
			enc.Encode(r)
		}(record{ID: id, Prompt: which, At: at})
	}
	wg.Wait()
}
