-- These identities are fictional. C7 can create and review payments so we can test self-approval.
INSERT INTO identities (id, institution, can_create, can_review, can_operate) VALUES
    ('C7',  'bank-a', true,  true,  false),
    ('A',   'bank-a', false, true,  false),
    ('B',   'bank-a', false, true,  false),
    ('D',   'bank-a', false, true,  false),
    ('OPS', 'bank-a', false, false, true),
    ('C9',  'bank-b', true,  true,  false);
