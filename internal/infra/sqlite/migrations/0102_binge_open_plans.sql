-- +goose Up
-- Owner-opened binge plans (ADR 0033 §2, §11, amended 2026-12-19).
--
-- The owner turns binge on for a show (Add media's Binge mode or the toggle
-- on its page). That approves a plan with no named people: it waits,
-- dormant and with no clock, until a user of its Cinema joins from Cinema,
-- and any of them joins at once. open_join marks such a plan. It is never
-- ended for having no members; turning the show's binge off ends it.
ALTER TABLE binge_plans ADD COLUMN open_join INTEGER NOT NULL DEFAULT 0;

-- The owner-invite path this replaces named Cinema people from watch
-- history as `invited` members. Nobody consented to those names, so they
-- go, and their plans become open ones anyone may join. The member state
-- CHECK still allows 'invited'; nothing writes it any more.
UPDATE binge_plans SET open_join = 1
 WHERE id IN (SELECT plan_id FROM binge_members WHERE state = 'invited');
DELETE FROM binge_members WHERE state = 'invited';
-- The requester of such a plan was its first invitee: unless they had
-- accepted (and are still a member), the plan has none.
UPDATE binge_plans SET requester_user_id = '', requester_name = ''
 WHERE open_join = 1 AND NOT EXISTS (SELECT 1 FROM binge_members b
   WHERE b.plan_id = binge_plans.id AND b.user_id = binge_plans.requester_user_id);
UPDATE binge_plans SET waiting = 'join' WHERE waiting = 'invited';

-- +goose Down
UPDATE binge_plans SET waiting = '' WHERE waiting = 'join';
ALTER TABLE binge_plans DROP COLUMN open_join;
