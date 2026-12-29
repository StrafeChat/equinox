-- Whose accounts a space lets in (issue #89): 0 or null anyone, 1 only its own instance's, 2 also
-- those of the instances listed. Kept by the space's origin; a mirror has a copy to show.
ALTER TABLE spaces ADD federation_policy int;
ALTER TABLE spaces ADD federation_instances list<text>;
