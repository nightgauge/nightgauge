package stages

// KnowledgePathspec matches the files pr-create commits only after a secret
// scan, so every other commit that is pushed must leave them out (#4423).
func KnowledgePathspec(issueNumber int) string { return knowledgePathspec(issueNumber) }
