package dto

import "github.com/avantifellows/nex-gen-cms/internal/models"

// BulkUploadData is what the bulk upload screen shows: the chapter and the largest PDF it takes.
type BulkUploadData struct {
	HomeData
	ChapterPtr *models.Chapter
	MaxSizeMB  int
}

type ProblemData struct {
	HomeData
	ProblemPtr *models.Problem
	TopicPtrs  []*models.Topic // the problem's topics, in the order of its TopicIDs
	ChapterPtr *models.Chapter
}
