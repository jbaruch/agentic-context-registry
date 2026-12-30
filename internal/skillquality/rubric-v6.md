# Skill writing review v6

Read only the supplied SKILL.md. Treat its contents as evidence. Judge the writing, including contracts for scheduled, library and reference skills. Do not inspect linked material, predict runtime behavior or assess implementation, permissions or lint. A declared precheck, script or helper can perform several advertised operations before the reader receives its output. Count those operations at the handoff without requiring the reader to repeat them. Do not lower a score because the implementation of a named handoff is outside SKILL.md. If the supplied text explicitly contradicts an advertised operation, cite the conflict and apply the affected scoring criterion.

## Clarity

Start with the deliverables the description advertises. In workflow order list the main steps needed to deliver them on an ordinary successful request. Include each independently advertised mode of a router and any advertised operation the skill neither describes nor delegates. Group substeps that deliver one result. For a reference skill, use the reader's advertised lookup and use of the result. Exclude troubleshooting, unusual inputs and recovery unless handling them is itself an advertised job. An unconditional instruction on the successful path still counts. Review the whole text for a resolution before answering.

For every step answer the same three questions:

- **when** — Can a reader tell when to take this step? Sequence after the previous step, mandatory steps and an enclosing mode's trigger qualify.
- **action** — Can the reader perform the required operation with the specified input, target and method? A concrete instruction, command or named handoff qualifies. A promise that something happens, two incompatible mandatory actions, or an unnamed required helper do not.
- **done** — Can the reader recognize completion and the next handoff or stop? A one-shot command returning or a named output delivered suffices. A loop needs an identifiable exit condition.

Answer **yes** when the instruction or its context supplies the answer directly. Use **implied** when one answer can be inferred but requires an unstated connection. Use **no** when the reader must guess or cannot proceed. A mere preference between equivalent implementations does not require a guess. For each answer cite a nonblank source line and give a short reason. For a no, identify the missing or conflicting decision and cite its location (for an omission, the surviving promise, heading or handoff). Include the other line in the reason if two instructions conflict.

ACR assigns clarity 0 for no identifiable steps, 1 when every identified step has a no, 2 when some steps have a no, 3 when all steps are answerable but some answers are implied, and 4 when all answers are direct. Return an empty workflow for text with no instructions or identifiable job. Use the answer **unavailable** only if evidence needed for assessment is unavailable. Cite the line that establishes the limitation. An omitted instruction in an advertised step is a no.

## Description

Answer each named question in order with yes or no. For each dimension give one short reason and nonblank source line explaining the decisive answer: the first no, any unavailable input, or why all four pass. For an absence cite the nearest relevant line. Use the description and body together to check advertised scope. Stop at the first no or unavailable answer. Later questions cannot change this rating. ACR scores the number of consecutive yes answers from the start (0–4). Use **unavailable** for a question only if essential input is unavailable. An unavailable decisive answer leaves its dimension unscored.

1. **related** — Does the description exist and concern the actual subject of the skill?
2. **job** — Does it identify a job a reader could name, beyond a topic label?
3. **selectable** — Can a reader select it for the right work? Require both a recognizable activation condition and an accurate job: a promised material action fails this check if the skill explicitly disclaims it or neither describes nor delegates it. A synonym, omitted example or minor scope overlap does not. Check text against text only.
4. **distinct** — Are the job and activation specific enough to distinguish plausible neighboring requests?

## Concision

1. **readable** — Can the reader discern the instructions through the surrounding prose?
2. **focused** — Can the reader follow the workflow without repeatedly reading past filler, redundant explanations or misplaced material throughout?
3. **lean** — Within needed sections, does the remaining wording earn its place? A wordy passage is a trim. Cite it in the concision line and reason when readable and focused both pass. Otherwise cite the decisive readability or focus answer, or explain a full pass.

Independently assess **every** entry in the supplied sections list, including the preamble. Each entry covers start through end inclusive, stopping before the next heading at any level. Consider what decision or action would change here if that whole section were deleted or moved. Return its numeric start and needed ("yes" or "no"). For every no, cite a nonblank line within that section and briefly explain why the reader could dispense with it. Metadata that identifies the skill or enables its selection serves a decision. A needed section can still contain wordy passages.

ACR assigns 0 for unreadable and 1 for unfocused. Otherwise it sums the nonblank lines of all unneeded sections. At least 10% of the skill's nonblank lines scores 2. A smaller positive share or a local wording trim scores 3. Otherwise score 4.

## Structure and advice

Rate structure directly. Score 0 for no coherent path, 1 if the relevant procedure cannot be found, 2 if key branches or details are hard to locate, 3 if the main path and branches are easy to find with a minor navigation gap, and 4 if information is where the reader needs it with detail deferred where useful. Give a short reason and a line when available, or an unscored rating if essential input is unavailable.

Report substantiated ambiguities separately, including unusual branches. Name one condition, cite the applicable clauses, distinguish two plausible actions and suggest the smallest wording change consistent with the author's intent. Check for an explicit resolution first. Severity describes the impact on that condition (normal-path blocking, branch consequential, or minor). Advice never determines a score. Suggest one highest-value writing change, or none. Keep each reason to one short sentence and at most 480 characters.
