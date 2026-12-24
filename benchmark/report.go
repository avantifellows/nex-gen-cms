package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// report writes one self-contained HTML page: the scores against the gold, then every problem side by side with
// the page it came from, so that a person can say which reading is right.
func report(out, goldPath string, models []ModelConfig) error {
	gold, err := loadGold(goldPath)
	if err != nil {
		return err
	}
	runs, err := loadRuns(out)
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		return fmt.Errorf("no results in %s/runs: run the benchmark first", out)
	}

	var page strings.Builder
	page.WriteString(pageHead)

	// scores
	page.WriteString("<h2>1. Scores against the answer keys</h2>\n")
	page.WriteString("<p class=hint>Found = gold problems the model read. Extra = problems that are not in the gold or are duplicates. The figure flag is whether the model said the problem needs a diagram, as the gold does. Stem = the problem text holds the key phrase of the gold. Options differ from baseline = problems whose option text is not the same as the first model's (ignoring LaTeX styling and spacing), counted over the problems both read.</p>\n")
	writeSummary(&page, gold, runs, models)

	// every problem, side by side, from the first run of each model
	page.WriteString("<h2>2. Problem by problem</h2>\n")
	page.WriteString(`<div class=bar><label><input type=checkbox id=onlydiff> Show only problems where the models differ or miss</label>
<span id=tally class=tally></span> <button id=export>Export my marks</button></div>` + "\n")

	pdfNames := make([]string, 0, len(gold.PDFs))
	for name := range gold.PDFs {
		pdfNames = append(pdfNames, name)
	}
	sort.Strings(pdfNames)
	for _, pdf := range pdfNames {
		writeProblems(&page, out, pdf, gold.PDFs[pdf], runs, models)
	}

	page.WriteString("<h2>3. What the models rejected or failed on</h2>\n")
	writeRejected(&page, runs, models)

	page.WriteString(pageTail)
	path := filepath.Join(out, "report.html")
	if err := os.WriteFile(path, []byte(page.String()), 0o644); err != nil {
		return err
	}
	fmt.Println("report written to", path)
	return nil
}

// runs[model][pdf][run number]
type runIndex map[string]map[string]map[int]RunResult

func loadRuns(out string) (runIndex, error) {
	files, _ := filepath.Glob(filepath.Join(out, "runs", "*.json"))
	index := runIndex{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		var run RunResult
		if err := json.Unmarshal(data, &run); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if index[run.Model] == nil {
			index[run.Model] = map[string]map[int]RunResult{}
		}
		if index[run.Model][run.PDF] == nil {
			index[run.Model][run.PDF] = map[int]RunResult{}
		}
		index[run.Model][run.PDF][run.Run] = run
	}
	return index, nil
}

func (r runIndex) firstRun(model, pdf string) (RunResult, bool) {
	best, found := RunResult{}, false
	for n, run := range r[model][pdf] {
		if !found || n < best.Run {
			best, found = run, true
		}
	}
	return best, found
}

func cost(model ModelConfig, in, out int) string {
	if model.InputPer1M == 0 && model.OutputPer1M == 0 {
		return "n/a"
	}
	return fmt.Sprintf("$%.3f", float64(in)/1e6*model.InputPer1M+float64(out)/1e6*model.OutputPer1M)
}

func frac(a, b int) string {
	if b == 0 {
		return "-"
	}
	return fmt.Sprintf("%d/%d <small>%.0f%%</small>", a, b, 100*float64(a)/float64(b))
}

func writeSummary(page *strings.Builder, gold *Gold, runs runIndex, models []ModelConfig) {
	page.WriteString("<table><tr><th>Model<th>Run<th>Found<th>Extra<th>Type<th>Options<th>Answer<th>Figure flag<th>Stem<th>Options differ from baseline<th>Rejected<th>Failed chunks<th>Calls<th>Tokens in / out<th>Time<th>Cost</tr>\n")
	for _, model := range models {
		if model.Incompatible != "" {
			fmt.Fprintf(page, "<tr><td>%s<td colspan=14>%s</tr>\n", html.EscapeString(model.Name), html.EscapeString(model.Incompatible))
			continue
		}
		runNumbers := map[int]bool{}
		for _, perRun := range runs[model.Name] {
			for n := range perRun {
				runNumbers[n] = true
			}
		}
		numbers := make([]int, 0, len(runNumbers))
		for n := range runNumbers {
			numbers = append(numbers, n)
		}
		sort.Ints(numbers)
		for _, n := range numbers {
			var total Metrics
			var calls, in, outTokens, optCompared, optDiffer int
			var seconds float64
			for pdf, goldPDF := range gold.PDFs {
				run, ok := runs[model.Name][pdf][n]
				if !ok {
					continue
				}
				if base, ok := runs[models[0].Name][pdf][n]; ok && model.Name != models[0].Name {
					c, d, _ := optionDifferences(base, run)
					optCompared += c
					optDiffer += d
				}
				m, _ := score(goldPDF, run)
				total.Gold += m.Gold
				total.Found += m.Found
				total.Extra += m.Extra
				total.TypeOK += m.TypeOK
				total.OptionsOK += m.OptionsOK
				total.OptionsOf += m.OptionsOf
				total.AnswerOK += m.AnswerOK
				total.FigureOK += m.FigureOK
				total.StemOK += m.StemOK
				total.Rejected += m.Rejected
				total.FailedChunks += m.FailedChunks
				calls += run.Calls
				in += run.InputTokens
				outTokens += run.OutputTokens
				seconds += run.Seconds
			}
			optCell := "-"
			if model.Name != models[0].Name {
				optCell = fmt.Sprintf("%d of %d", optDiffer, optCompared)
			}
			fmt.Fprintf(page, "<tr><td>%s<td>%d<td>%s<td>%d<td>%s<td>%s<td>%s<td>%s<td>%s<td>%s<td>%d<td>%d<td>%d<td>%d / %d<td>%.0fs<td>%s</tr>\n",
				html.EscapeString(model.Name), n, frac(total.Found, total.Gold), total.Extra,
				frac(total.TypeOK, total.Found), frac(total.OptionsOK, total.OptionsOf), frac(total.AnswerOK, total.Found),
				frac(total.FigureOK, total.Found), frac(total.StemOK, total.Found), optCell, total.Rejected, total.FailedChunks,
				calls, in, outTokens, seconds, cost(model, in, outTokens))
		}
	}
	page.WriteString("</table>\n")
}

func writeProblems(page *strings.Builder, out, pdf string, goldPDF GoldPDF, runs runIndex, models []ModelConfig) {
	label := strings.TrimSuffix(pdf, ".pdf")
	id := slug(pdf)
	fmt.Fprintf(page, "<h3 class=pdf>%s</h3><p class=hint>%s</p>\n", html.EscapeString(label), html.EscapeString(goldPDF.Notes))

	// the pages, once each, for the viewer
	images, _ := filepath.Glob(filepath.Join(out, "pages", id, "*.png"))
	sort.Strings(images)
	for i, image := range images {
		data, err := os.ReadFile(image)
		if err != nil {
			continue
		}
		fmt.Fprintf(page, "<template id=\"pg-%s-%d\"><img src=\"data:image/png;base64,%s\"></template>\n", id, i+1, base64.StdEncoding.EncodeToString(data))
	}

	first := map[string]RunResult{}
	verdicts := map[string]map[int]Verdict{}
	byNumber := map[string]map[int]ProblemOut{}
	rejectedBy := map[string]map[int]string{}
	optionDiffs := map[string]map[int]bool{}
	for _, model := range models {
		run, ok := runs.firstRun(model.Name, pdf)
		if !ok || model.Incompatible != "" {
			continue
		}
		first[model.Name] = run
		_, verdicts[model.Name] = score(goldPDF, run)
		byNumber[model.Name] = map[int]ProblemOut{}
		for _, problem := range run.Problems {
			if _, dup := byNumber[model.Name][problem.Number]; !dup {
				byNumber[model.Name][problem.Number] = problem
			}
		}
		rejectedBy[model.Name] = map[int]string{}
		for _, rejected := range run.Rejected {
			rejectedBy[model.Name][rejected.Number] = rejected.Reason
		}
	}

	if baseRun, ok := first[models[0].Name]; ok {
		for _, model := range models[1:] {
			if run, ran := first[model.Name]; ran {
				_, _, optionDiffs[model.Name] = optionDifferences(baseRun, run)
			}
		}
	}

	for _, expected := range goldPDF.Problems {
		signatures := map[string]bool{}
		allFound := true
		var pages string
		for _, model := range models {
			if _, ran := first[model.Name]; !ran {
				continue
			}
			problem, ok := byNumber[model.Name][expected.N]
			if !ok {
				allFound = false
				continue
			}
			signatures[squash(diffText(problem)+strings.Join(problem.Answers, ","))+fmt.Sprint(figureCount(problem))] = true
			if pages == "" {
				pages = problem.Pages
			}
		}
		agree := allFound && len(signatures) == 1

		fmt.Fprintf(page, "<section class=card data-agree=%t id=\"q-%s-%d\">\n", agree, id, expected.N)
		fmt.Fprintf(page, "<h4>Q%d <span class=gold>gold: %s, answer %s", expected.N, expected.Type, html.EscapeString(expected.Answer))
		if expected.Options != nil {
			fmt.Fprintf(page, ", %d options", *expected.Options)
		}
		if expected.Figure {
			page.WriteString(", has a figure")
		}
		page.WriteString("</span>")
		if expected.DisputedKey != "" {
			fmt.Fprintf(page, " <span class=warn title=\"%s\">key disputed</span>", html.EscapeString(expected.DisputedKey))
		}
		if agree {
			page.WriteString(" <span class=ok>all models agree</span>")
		} else {
			page.WriteString(" <span class=bad>models differ or miss</span>")
		}
		fmt.Fprintf(page, " <button class=view data-pages=\"%s\">View the PDF page</button></h4>\n", pageIDs(id, pages, len(images)))

		page.WriteString("<div class=cols>\n")
		base := byNumber[models[0].Name][expected.N]
		baseText := diffText(base)
		for _, model := range models {
			problem, found := byNumber[model.Name][expected.N]
			fmt.Fprintf(page, "<div class=col><h5>%s", html.EscapeString(model.Name))
			if found {
				v := verdicts[model.Name][expected.N]
				page.WriteString(badge("type", v.TypeOK) + badge("options", v.OptionsOK) + badge("answer", v.AnswerOK) + badge("figure flag", v.FigureOK) + badge("stem", v.StemOK))
				if model.Name != models[0].Name {
					page.WriteString(badge("option text = baseline", !optionDiffs[model.Name][expected.N]))
				}
			}
			page.WriteString("</h5>\n")
			if _, ran := first[model.Name]; !ran {
				if model.Incompatible != "" {
					fmt.Fprintf(page, "<p class=missing>%s</p></div>\n", html.EscapeString(model.Incompatible))
				} else {
					page.WriteString("<p class=missing>No results for this model on this PDF (it was not run).</p></div>\n")
				}
				continue
			}
			if !found {
				reason := rejectedBy[model.Name][expected.N]
				if reason == "" {
					reason = "not read"
				}
				fmt.Fprintf(page, "<p class=missing>Not found. %s</p>\n", html.EscapeString(reason))
			} else {
				fmt.Fprintf(page, "<div class=q>%s</div>\n<ol type=A class=opts>", problem.Question)
				for _, option := range problem.Options {
					fmt.Fprintf(page, "<li>%s</li>", option)
				}
				page.WriteString("</ol>\n")
				fmt.Fprintf(page, "<p class=\"ans %s\">Answer: %s <small>(%s%s)</small></p>\n", answerClass(verdicts[model.Name][expected.N]),
					html.EscapeString(strings.Join(problem.Answers, ", ")), problem.Subtype, solvedNote(problem))
				if count := figureCount(problem); count > 0 {
					place := figurePlace(problem)
					if place != "" {
						place = ", " + place
					}
					fmt.Fprintf(page, "<p class=figinfo>Figures attached: %d%s</p>\n", count, place)
				}
				if model.Name != models[0].Name && base.Number != 0 {
					fmt.Fprintf(page, "<details><summary>Word differences from %s</summary><div class=diff>%s</div></details>\n",
						html.EscapeString(models[0].Name), wordDiff(baseText, diffText(problem)))
				}
				if problem.Solution != "" {
					fmt.Fprintf(page, "<details><summary>Solution the model gave</summary><div>%s</div></details>\n", problem.Solution)
				}
			}
			fmt.Fprintf(page, "<div class=mark data-key=\"%s|%d|%s\"></div></div>\n", id, expected.N, html.EscapeString(model.Name))
		}
		page.WriteString("</div></section>\n")
	}
}

func badge(name string, ok bool) string {
	if ok {
		return fmt.Sprintf(" <span class=ok>%s</span>", name)
	}
	return fmt.Sprintf(" <span class=bad>%s</span>", name)
}

func answerClass(v Verdict) string {
	if v.AnswerOK {
		return "right"
	}
	return "wrong"
}

func solvedNote(problem ProblemOut) string {
	if problem.Solved {
		return ", the model solved it"
	}
	return ""
}

// pageIDs says which page pictures belong to a problem read from "3" or "2-3", or all pages when that is unknown.
func pageIDs(id, pages string, total int) string {
	from, to := 1, total
	if pages != "" {
		parts := strings.SplitN(pages, "-", 2)
		if a, err := strconv.Atoi(strings.TrimSpace(parts[0])); err == nil {
			from, to = a, a
			if len(parts) == 2 {
				if b, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
					to = b
				}
			}
		}
	}
	var ids []string
	for p := from; p <= to && p <= total; p++ {
		ids = append(ids, fmt.Sprintf("pg-%s-%d", id, p))
	}
	return strings.Join(ids, " ")
}

// diffText is the question and options of a problem as plain text, for comparing readings.
func diffText(problem ProblemOut) string {
	text := figureFree(problem.Question)
	for i, option := range problem.Options {
		text += fmt.Sprintf(" (%c) %s", 'A'+i, figureFree(option))
	}
	return text
}

// figureFree is the text of some HTML without its pictures, so that where a model put a figure is not a difference
// in the text. Figures are compared on their own, by count and place.
func figureFree(htmlText string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(plain(htmlText), "[figure]", " ")), " ")
}

func figureCount(problem ProblemOut) int {
	count := strings.Count(problem.Question, "<img")
	for _, option := range problem.Options {
		count += strings.Count(option, "<img")
	}
	return count
}

// figurePlace says where the pictures of the question are: before the text, inside it, or after it.
func figurePlace(problem ProblemOut) string {
	marked := imgTag.ReplaceAllString(problem.Question, "@")
	text := strings.TrimSpace(tags.ReplaceAllString(marked, ""))
	switch {
	case !strings.Contains(text, "@"):
		return ""
	case strings.HasPrefix(text, "@"):
		return "before the text"
	case strings.HasSuffix(text, "@"):
		return "after the text"
	}
	return "inside the text"
}

// wordDiff shows the words of other that are not in base, marked, using the longest run of words they share.
func wordDiff(base, other string) string {
	a, b := strings.Fields(base), strings.Fields(other)
	dp := make([][]int, len(a)+1)
	for i := range dp {
		dp[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	var out strings.Builder
	i, j := 0, 0
	for j < len(b) {
		switch {
		case i < len(a) && a[i] == b[j]:
			out.WriteString(html.EscapeString(b[j]) + " ")
			i++
			j++
		case i < len(a) && dp[i+1][j] >= dp[i][j+1]:
			i++
		default:
			out.WriteString("<mark>" + html.EscapeString(b[j]) + "</mark> ")
			j++
		}
	}
	if out.Len() == 0 {
		return "(no text)"
	}
	return out.String()
}

func writeRejected(page *strings.Builder, runs runIndex, models []ModelConfig) {
	any := false
	for _, model := range models {
		if model.Incompatible != "" {
			continue
		}
		pdfs := make([]string, 0)
		for pdf := range runs[model.Name] {
			pdfs = append(pdfs, pdf)
		}
		sort.Strings(pdfs)
		for _, pdf := range pdfs {
			run, _ := runs.firstRun(model.Name, pdf)
			for _, rejected := range run.Rejected {
				any = true
				fmt.Fprintf(page, "<p><b>%s</b> on %s, Q%d (pages %s): %s <i>%s</i></p>\n", html.EscapeString(model.Name), html.EscapeString(pdf),
					rejected.Number, html.EscapeString(rejected.Pages), html.EscapeString(rejected.Reason), html.EscapeString(rejected.Preview))
			}
			for _, chunk := range run.Chunks {
				if chunk.Failed {
					any = true
					fmt.Fprintf(page, "<p><b>%s</b> on %s: pages %s could not be read: %s</p>\n", html.EscapeString(model.Name), html.EscapeString(pdf),
						html.EscapeString(chunk.Pages), html.EscapeString(chunk.Err))
				}
			}
			if run.JobErr != "" {
				any = true
				fmt.Fprintf(page, "<p><b>%s</b> on %s: %s</p>\n", html.EscapeString(model.Name), html.EscapeString(pdf), html.EscapeString(run.JobErr))
			}
		}
	}
	if !any {
		page.WriteString("<p>Nothing was rejected and no page failed.</p>\n")
	}
}

const pageHead = `<!doctype html><html><head><meta charset=utf-8><title>Model benchmark: reading PDFs of problems</title>
<link rel=stylesheet href="https://cdn.jsdelivr.net/npm/katex@0.16.11/dist/katex.min.css">
<script defer src="https://cdn.jsdelivr.net/npm/katex@0.16.11/dist/katex.min.js"></script>
<script defer src="https://cdn.jsdelivr.net/npm/katex@0.16.11/dist/contrib/auto-render.min.js"></script>
<style>
body{font:14px/1.45 system-ui,sans-serif;margin:24px auto;max-width:1500px;padding:0 16px;color:#1b1b1b}
table{border-collapse:collapse;margin:8px 0 20px}td,th{border:1px solid #ccc;padding:4px 8px;text-align:left;font-size:13px}th{background:#f3f3f3}
small{color:#666}.hint{color:#555;max-width:900px}
.card{border:1px solid #d5d5d5;border-radius:6px;margin:14px 0;padding:10px 12px}
.card h4{margin:0 0 8px}.gold{font-weight:400;color:#555;font-size:12px}
.cols{display:flex;gap:12px;align-items:flex-start}.col{flex:1;min-width:0;border-left:3px solid #eee;padding-left:10px;overflow-wrap:anywhere}
.col h5{margin:0 0 6px}.q{margin:4px 0}.opts{margin:4px 0 4px 18px;padding:0}.opts li{margin:2px 0}
.ok{background:#e3f4e3;color:#1c6b1c;padding:0 5px;border-radius:3px;font-size:11px;font-weight:400}
.bad{background:#fbe3e3;color:#a02020;padding:0 5px;border-radius:3px;font-size:11px;font-weight:400}
.warn{background:#fff1cc;color:#8a5a00;padding:0 5px;border-radius:3px;font-size:11px}
.ans.right{color:#1c6b1c}.ans.wrong{color:#a02020}.missing{color:#a02020}
.figinfo{font-size:12px;color:#555;margin:2px 0}mark{background:#ffe08a}.diff{font-size:12px;color:#333}
.mark button{margin:2px 2px 0 0;border:1px solid #bbb;background:#fff;border-radius:4px;cursor:pointer;font-size:12px}
.mark button.on{background:#1b1b1b;color:#fff}.bar{position:sticky;top:0;background:#fff;padding:6px 0;border-bottom:1px solid #ddd;z-index:2}
.tally{margin-left:16px;font-size:12px}.col img,.q img{max-width:100%;height:auto}
dialog{max-width:95vw;max-height:95vh;overflow:auto}dialog img{max-width:100%}
</style></head><body>
<h1>Model benchmark: reading PDFs of problems</h1>
<p class=hint>Every model read the same PDFs through the real Bulk Upload pipeline (2-page chunks, answer key matched, figures cropped). Nothing was saved to the database. The first model is the baseline for the word differences. Mark each reading as right, minor or wrong, and the totals appear at the top of section 2.</p>
`

const pageTail = `
<dialog id=viewer><button onclick="viewer.close()">Close</button><div id=viewerbody></div></dialog>
<script>
const store=JSON.parse(localStorage.getItem('benchmark-marks')||'{}');
const labels=['right','minor','wrong'];
document.querySelectorAll('.mark').forEach(d=>{
  labels.forEach(l=>{const b=document.createElement('button');b.textContent=l;
    if(store[d.dataset.key]===l)b.className='on';
    b.onclick=()=>{store[d.dataset.key]=(store[d.dataset.key]===l?undefined:l);
      localStorage.setItem('benchmark-marks',JSON.stringify(store));
      d.querySelectorAll('button').forEach(x=>x.className=(store[d.dataset.key]===x.textContent?'on':''));tally();};
    d.appendChild(b);});
});
function tally(){
  const valid=new Set([...document.querySelectorAll('.mark')].map(d=>d.dataset.key));
  const t={};valid.forEach(k=>{const m=k.split('|')[2];t[m]=t[m]||{right:0,minor:0,wrong:0,todo:0};
    const v=store[k];if(v)t[m][v]++;else t[m].todo++;});
  tallyEl.textContent=Object.entries(t).map(([m,c])=>m+': '+c.right+' right, '+c.minor+' minor, '+c.wrong+' wrong, '+c.todo+' not marked yet').join('   |   ');}
const tallyEl=document.getElementById('tally');tally();
document.getElementById('export').onclick=()=>{const a=document.createElement('a');
  a.href=URL.createObjectURL(new Blob([JSON.stringify(store,null,1)],{type:'application/json'}));a.download='benchmark-marks.json';a.click();};
document.getElementById('onlydiff').onchange=e=>document.querySelectorAll('.card').forEach(c=>c.style.display=(e.target.checked&&c.dataset.agree==='true')?'none':'');
document.querySelectorAll('.view').forEach(b=>b.onclick=()=>{const body=document.getElementById('viewerbody');body.innerHTML='';
  b.dataset.pages.split(' ').forEach(id=>{const t=document.getElementById(id);if(t)body.appendChild(t.content.cloneNode(true));});viewer.showModal();});
window.addEventListener('load',()=>{if(window.renderMathInElement)renderMathInElement(document.body,{delimiters:[{left:'\\(',right:'\\)',display:false},{left:'\\[',right:'\\]',display:true}],throwOnError:false});});
</script></body></html>
`
