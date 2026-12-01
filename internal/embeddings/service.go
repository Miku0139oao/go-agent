package embeddings

// Service bundles the embedding components the runtime keeps alive for the
// process lifetime: the HTTP client (owned by Searcher and Indexer), the
// hybrid Searcher handed to session_search, and the background Indexer that
// keeps message_embeddings fresh. A nil Service means semantic recall is
// disabled.
type Service struct {
	Client   *Client
	Searcher *Searcher
	Indexer  *Indexer
}
