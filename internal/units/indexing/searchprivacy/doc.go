// Package searchprivacy keeps the folders with projects out of the search of
// macOS (Spotlight) through the list that System Settings shows as Search
// Privacy.
//
// macOS has no supported command that changes this list, so a person adds and
// removes the folders. The unit names the folders, reads the real list, and
// records which folders were left out before. Its undo asks only for the
// folders that were not. It writes nothing but that record.
package searchprivacy
