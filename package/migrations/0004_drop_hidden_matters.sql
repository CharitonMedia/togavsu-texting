-- Every firm user reaches every matter (Patrick's decision of December 19, 2026), so the
-- core no longer hides a matter from Texting while people read it. The list of matters the
-- matcher was refused, kept so triage could hide a conversation, has no use.
ALTER TABLE conversations DROP COLUMN hidden_matter_ids;
