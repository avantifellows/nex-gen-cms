package extraction

import (
	"context"
	"fmt"
	"log"
	"sync"
)

// solveBatchSize is how many problems one request to work out answers holds. The model thinks about each of
// them, so a small batch keeps one request short and loses less when it fails.
const solveBatchSize = 4

// applyKey gives each problem without an answer the answer that the PDF's key has under its number. Problems and
// entries are paired in the order they appear: the second problem numbered 1 gets the second entry numbered 1,
// so a paper whose numbering starts again in each section is still matched. An answer that does not fit its
// problem is not hidden; the problem is listed as rejected, with the reason.
func applyKey(problems []Extracted, rejected []Rejected, key []KeyEntry, taxonomy Taxonomy, incomplete bool) ([]Extracted, []Rejected) {
	entries := keyEntriesByNumber(problems, rejected, key, incomplete)

	seen := map[int]int{} // how many problems of each number have been met
	kept := problems[:0:0]
	for _, problem := range problems {
		position := seen[problem.Number]
		seen[problem.Number]++

		if !problem.Pending || problem.Number == 0 || position >= len(entries[problem.Number]) {
			kept = append(kept, problem)
			continue
		}
		entry := entries[problem.Number][position]
		if len(answered(entry.Answers)) == 0 {
			kept = append(kept, problem) // a solution with no answer to read: the model answers it
			continue
		}

		completed, reason := problem.withAnswer(entry.Answers, entry.Solution, false, taxonomy)
		if reason != "" {
			rejected = append(rejected, rejectedProblem(problem, "The answer in the PDF does not fit: "+reason))
			continue
		}
		kept = append(kept, *completed)
	}
	return kept, rejected
}

// keyEntriesByNumber groups the entries of the key by number. Extra entries are a key printed twice or a missing
// problem, which look alike; only a clean multiple is folded, else the model answers rather than a problem taking
// another section's entry.
func keyEntriesByNumber(problems []Extracted, rejected []Rejected, key []KeyEntry, incomplete bool) map[int][]KeyEntry {
	entries := map[int][]KeyEntry{}
	for _, entry := range key {
		entries[entry.Number] = append(entries[entry.Number], entry)
	}
	problemsNumbered := map[int]int{}
	for _, problem := range problems {
		problemsNumbered[problem.Number]++
	}
	leftOut := map[int]bool{} // numbers of problems that were read but rejected
	for _, gone := range rejected {
		leftOut[gone.Number] = true
	}
	for number, found := range entries {
		wanted := problemsNumbered[number]
		if wanted == 0 || len(found) <= wanted {
			continue
		}
		if incomplete || leftOut[number] || len(found)%wanted != 0 {
			delete(entries, number)
			continue
		}
		entries[number] = foldEntries(found, wanted)
	}
	return entries
}

// foldEntries joins the entries of one number into the given count, entry j into place j mod count, so that an
// answer list followed by solutions, which both number the same problems in the same order, become one entry
// each. Of the entries that share a place, the first answer and the first solution found are kept.
func foldEntries(entries []KeyEntry, count int) []KeyEntry {
	folded := make([]KeyEntry, count)
	for j, entry := range entries {
		place := &folded[j%count]
		place.Number = entry.Number
		if len(answered(place.Answers)) == 0 {
			place.Answers = entry.Answers
		}
		if place.Solution == "" {
			place.Solution = entry.Solution
		}
	}
	return folded
}

func rejectedProblem(problem Extracted, reason string) Rejected {
	return Rejected{Number: problem.Number, Pages: problem.Pages, Reason: reason, Preview: preview(problem.raw.Question)}
}

// solve asks the model for the answers of the problems that no answer was found for, and marks them as solved by
// the model. A problem that depends on a figure is solved with the figure in front of the model, when the figure
// was found; when it was not, the model would only see its description and guess, so the problem is listed as
// rejected instead.
func (j *Jobs) solve(running *job, problems []Extracted, rejected []Rejected) ([]Extracted, []Rejected) {
	pending, dropped, rejected := splitUnanswered(running, problems, rejected)
	running.setSolveTotal(len(pending))

	outcomes := j.askForAnswers(running, problems, pending)
	rejected = takeSolved(running, problems, pending, outcomes, dropped, rejected)

	kept := problems[:0:0]
	for index, problem := range problems {
		if !dropped[index] {
			kept = append(kept, problem)
		}
	}
	return kept, rejected
}

// splitUnanswered lists the indexes of the problems to ask the model about, and rejects those whose figure is missing.
func splitUnanswered(running *job, problems []Extracted, rejected []Rejected) (pending []int, dropped map[int]bool, _ []Rejected) {
	dropped = map[int]bool{}
	for index, problem := range problems {
		if !problem.Pending {
			continue
		}
		if problem.HasFigure && len(problem.question(running.figures).Figures) == 0 {
			rejected = append(rejected, rejectedProblem(problem, "The PDF gives no answer, and the problem depends on a figure, so it cannot be worked out from its text."))
			dropped[index] = true
			continue
		}
		pending = append(pending, index)
	}
	return pending, dropped, rejected
}

// solveOutcome is what one request for answers came back with.
type solveOutcome struct {
	worked []Worked
	err    error
}

// askForAnswers sends the pending problems to the model in batches, a few at a time, and returns each batch's outcome.
func (j *Jobs) askForAnswers(running *job, problems []Extracted, pending []int) []solveOutcome {
	outcomes := make([]solveOutcome, (len(pending)+solveBatchSize-1)/solveBatchSize)

	var wait sync.WaitGroup
	slots := make(chan struct{}, j.parallel)
	for batch := range outcomes {
		first := batch * solveBatchSize
		indexes := pending[first:min(first+solveBatchSize, len(pending))]
		wait.Add(1)
		slots <- struct{}{}
		go func() {
			defer wait.Done()
			defer func() { <-slots }()
			outcomes[batch] = j.solveBatch(running, problems, indexes)
		}()
	}
	wait.Wait()
	return outcomes
}

// solveBatch asks the model about the problems at these indexes. A panic is turned into a failed outcome, so that
// it cannot end the server from a background goroutine.
func (j *Jobs) solveBatch(running *job, problems []Extracted, indexes []int) (result solveOutcome) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("bulk upload: working out answers panicked: %v", recovered)
			result = solveOutcome{err: fmt.Errorf("working out the answers failed unexpectedly")}
		}
		running.addSolved(len(indexes))
	}()

	questions := make([]Question, len(indexes))
	for i, index := range indexes {
		questions[i] = problems[index].question(running.figures)
	}
	ctx, cancel := context.WithTimeout(context.Background(), j.chunkTimeout)
	defer cancel()
	worked, err := j.extractor.Solve(ctx, questions)
	if err != nil {
		log.Printf("bulk upload: working out answers: %v", err)
	}
	return solveOutcome{worked: worked, err: err}
}

// takeSolved puts the model's answers into the problems, and rejects the ones it could not answer or answered wrongly.
func takeSolved(running *job, problems []Extracted, pending []int, outcomes []solveOutcome, dropped map[int]bool, rejected []Rejected) []Rejected {
	for batch, result := range outcomes {
		first := batch * solveBatchSize
		for i, index := range pending[first:min(first+solveBatchSize, len(pending))] {
			problem := problems[index]
			reason := "The PDF gives no answer, and the model could not work one out."
			if result.err != nil {
				reason = "The PDF gives no answer, and working it out failed. Try uploading it again."
			} else if i < len(result.worked) && len(result.worked[i].Answers) > 0 {
				completed, why := problem.withAnswer(result.worked[i].Answers, result.worked[i].Solution, true, running.taxonomy)
				if why == "" {
					problems[index] = *completed
					continue
				}
				reason = "The PDF gives no answer, and the model's answer does not fit: " + why
			}
			rejected = append(rejected, rejectedProblem(problem, reason))
			dropped[index] = true
		}
	}
	return rejected
}

func (r *job) setSolveTotal(total int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.solveTotal = total
}

func (r *job) addSolved(count int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.solveDone += count
}
