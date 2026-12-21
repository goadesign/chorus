/* Let the dashboard choose an exact client, model, and supported effort. */
(function () {
  "use strict";

  // modelIDRule is Start's rule for an exact model ID, from ModelChoice in
  // design/agent_launch.go: no leading dash, which a client would read as a
  // flag, and no control characters. Start also allows at most 200
  // characters, counted as code points.
  const modelIDRule = /^[^\s\x00-\x1f\x7f-](?:[^\x00-\x1f\x7f]*[^\s\x00-\x1f\x7f])?$/;
  const modelIDMax = 200;

  function element(tag, className, label) {
    const node = document.createElement(tag);
    node.className = className;
    if (label) node.textContent = label;
    return node;
  }

  // Mount once a destination offers at least one client. The picker owns
  // the temporary selection and reports null while a custom ID is empty or
  // breaks Start's rule, so Start stays off and nothing looks pending.
  function mount(host, clients, onChange, previous) {
    const fields = element("div", "agent-model-fields");
    const modelField = element("div", "agent-model-field");
    const trigger = element("button", "agent-model-trigger");
    trigger.type = "button";
    trigger.setAttribute("aria-expanded", "false");
    trigger.setAttribute("aria-controls", "agent-model-popup");

    const popup = element("div", "agent-model-popup");
    popup.id = "agent-model-popup";
    popup.hidden = true;
    const search = element("input", "agent-model-search");
    search.type = "search";
    search.placeholder = "Filter clients and models";
    search.setAttribute("aria-label", "Filter clients and models");
    search.setAttribute("role", "combobox");
    search.setAttribute("aria-autocomplete", "list");
    search.setAttribute("aria-expanded", "false");
    search.setAttribute("aria-controls", "agent-model-options");
    const list = element("div", "agent-model-options");
    list.id = "agent-model-options";
    list.setAttribute("role", "listbox");
    list.setAttribute("aria-label", "Coding clients and models");
    const empty = element("div", "agent-model-empty");
    empty.setAttribute("role", "status");
    popup.append(search, list, empty);
    modelField.append(element("span", "agent-model-label", "Model"), trigger);

    const effortField = element("div", "agent-model-field agent-model-effort");
    const effortTrigger = element("button", "agent-model-trigger agent-model-effort-trigger");
    effortTrigger.type = "button";
    effortTrigger.setAttribute("role", "combobox");
    effortTrigger.setAttribute("aria-expanded", "false");
    effortTrigger.setAttribute("aria-controls", "agent-model-options");
    effortField.append(element("span", "agent-model-label", "Effort"), effortTrigger);
    const customField = element("label", "agent-model-field agent-model-custom");
    const customInput = element("input", "agent-model-custom-input");
    customInput.type = "text";
    customInput.autocomplete = "off";
    customInput.spellcheck = false;
    const customProblem = element("span", "agent-model-custom-problem");
    customProblem.id = "agent-model-custom-problem";
    customProblem.hidden = true;
    customInput.setAttribute("aria-describedby", customProblem.id);
    customField.append(element("span", "agent-model-label", "Custom model ID"), customInput, customProblem);
    fields.append(modelField, popup, effortField, customField);
    host.append(fields);

    let menu = null;
    let visible = [];
    let active = -1;

    const groups = clients.map((client) => {
      const options = [
        { id: null, label: "Default model", efforts: client.defaultEfforts },
        ...client.models,
      ];
      if (client.customModel.allowed) {
        options.push({ id: null, label: "Custom model ID…", efforts: client.customModel.efforts, custom: true });
      }
      return options.map((option) => ({ ...option, client }));
    });
    const previousGroup = previous && groups.find(group => group[0].client.id === previous.client);
    let selection = previousGroup?.find(option => !option.custom && option.id === previous.model);
    if (!selection && previous?.custom) {
      selection = previousGroup?.find(option => option.custom);
      if (selection) customInput.value = previous.model;
    }
    selection ??= (previousGroup ?? groups[0])[0];
    let effort = selection.efforts.includes(previous?.effort) ? previous.effort : selection.initialEffort ?? null;

    function publish() {
      const model = selection.custom ? customInput.value.trim() : selection.id;
      const refused = selection.custom && model !== "" &&
        (!modelIDRule.test(model) || [...model].length > modelIDMax);
      customInput.setAttribute("aria-invalid", String(refused));
      customProblem.hidden = !refused;
      customProblem.textContent = refused
        ? "Use a model ID that doesn’t start with “-”, has no control characters and has at most 200 characters."
        : "";
      onChange(selection.custom && (!model || refused) ? null : { client: selection.client.id, model, effort },
        selection.client.id, Boolean(selection.custom));
    }

    function effortLabel(value) {
      if (value === null) return "Default";
      if (value === "xhigh") return "Extra high";
      return value[0].toUpperCase() + value.slice(1);
    }

    function renderFields() {
      const label = selection.client.label + " · " + selection.label;
      trigger.textContent = label;
      trigger.setAttribute("aria-label", "Model: " + label);
      customField.hidden = !selection.custom;
      effortField.hidden = selection.efforts.length === 0;
      effortTrigger.textContent = effortLabel(effort);
      effortTrigger.setAttribute("aria-label", "Effort: " + effortLabel(effort));
      publish();
    }

    function close(refocus) {
      if (menu === null) return;
      const owner = menu === "model" ? trigger : effortTrigger;
      const focus = menu === "model" ? search : effortTrigger;
      menu = null;
      popup.hidden = true;
      if (owner !== focus) owner.setAttribute("aria-expanded", "false");
      focus.setAttribute("aria-expanded", "false");
      focus.removeAttribute("aria-activedescendant");
      if (refocus) owner.focus({ preventScroll: true });
    }

    function choose(option) {
      if (selection.client !== option.client || !option.efforts.includes(effort)) effort = option.initialEffort ?? null;
      if (selection !== option) customInput.value = "";
      selection = option;
      close(false);
      renderFields();
      (option.custom ? customInput : trigger).focus({ preventScroll: true });
    }

    function chooseEffort(value) {
      effort = value;
      close(true);
      renderFields();
    }

    // Scroll only the list. Moving focus through models must never scroll the
    // conversation, even when the popup is inside a scrollable dialog.
    function activate(index) {
      const focus = menu === "model" ? search : effortTrigger;
      visible[active]?.row.classList.remove("is-active");
      active = index;
      const match = visible[active];
      if (!match) {
        focus.removeAttribute("aria-activedescendant");
        return;
      }
      const { row } = match;
      row.classList.add("is-active");
      focus.setAttribute("aria-activedescendant", row.id);
      const { top, bottom } = row.getBoundingClientRect();
      const start = list.getBoundingClientRect().top;
      const end = start + list.clientHeight;
      if (top < start) list.scrollTop += top - start;
      else if (bottom > end) list.scrollTop += bottom - end;
    }

    function renderOptions(preferSelection) {
      const model = menu === "model";
      const terms = model ? search.value.toLowerCase().trim().split(/\s+/).filter(Boolean) : [];
      const levels = selection.initialEffort ? selection.efforts : [null, ...selection.efforts];
      const sections = model ? groups : [levels.map((id) => ({ id, label: effortLabel(id) }))];
      visible = [];
      active = -1;
      list.replaceChildren();
      for (const group of sections) {
        const matches = group.filter((option) => {
          if (!model) return true;
          const text = [option.client.label, option.label, option.id].join(" ").toLowerCase();
          return terms.every((term) => text.includes(term));
        });
        if (matches.length === 0) continue;
        const section = model ? element("div", "agent-model-group") : list;
        if (model) {
          section.setAttribute("role", "group");
          section.setAttribute("aria-label", matches[0].client.label);
          const heading = element("div", "agent-model-group-label", matches[0].client.label);
          heading.setAttribute("aria-hidden", "true");
          section.append(heading);
        }
        for (const option of matches) {
          const row = element("div", "agent-model-option", option.label);
          row.id = "agent-model-option-" + visible.length;
          row.setAttribute("role", "option");
          const selected = model ? option === selection : option.id === effort;
          row.setAttribute("aria-selected", String(selected));
          const pick = model ? () => choose(option) : () => chooseEffort(option.id);
          row.addEventListener("mousedown", (event) => event.preventDefault());
          row.addEventListener("click", pick);
          section.append(row);
          visible.push({ selected, pick, row });
        }
        if (model) list.append(section);
      }
      empty.textContent = visible.length === 0 ? "No matching clients or models." : "";
      list.scrollTop = 0;
      const selected = preferSelection ? visible.findIndex((match) => match.selected) : -1;
      activate(Math.max(0, selected));
    }

    function open(kind) {
      close(false);
      menu = kind;
      const model = kind === "model";
      const owner = model ? trigger : effortTrigger;
      const focus = model ? search : effortTrigger;
      search.hidden = !model;
      popup.dataset.kind = kind;
      popup.hidden = false;
      if (owner !== focus) owner.setAttribute("aria-expanded", "true");
      focus.setAttribute("aria-expanded", "true");
      list.setAttribute("aria-label", model ? "Coding clients and models" : "Effort levels");
      search.value = "";
      renderOptions(true);
      focus.focus({ preventScroll: true });
    }

    trigger.addEventListener("click", () => {
      if (menu !== "model") open("model");
      else close(true);
    });
    trigger.addEventListener("mousedown", (event) => {
      if (menu === "model") event.preventDefault();
    });
    trigger.addEventListener("keydown", (event) => {
      if (menu !== "model" && event.key === "ArrowDown") {
        event.preventDefault();
        open("model");
      }
    });
    popup.addEventListener("focusout", (event) => {
      if (menu === "model" && !popup.contains(event.relatedTarget)) close(false);
    });
    search.addEventListener("input", () => renderOptions(false));
    function optionKey(event) {
      if (event.isComposing) return;
      if (event.key === "Escape") {
        event.preventDefault();
        event.stopPropagation();
        close(true);
      } else if (event.key === "Enter" || (menu === "effort" && event.key === " ")) {
        event.preventDefault();
        visible[active]?.pick();
      } else if (event.key === "ArrowDown" || event.key === "ArrowUp") {
        event.preventDefault();
        const step = event.key === "ArrowDown" ? 1 : -1;
        activate(Math.max(0, Math.min(visible.length - 1, active + step)));
      }
    }
    search.addEventListener("keydown", optionKey);
    effortTrigger.addEventListener("click", () => {
      if (menu === "effort") close(true);
      else open("effort");
    });
    effortTrigger.addEventListener("keydown", (event) => {
      if (menu === "effort") optionKey(event);
      else if (event.key === "ArrowDown" || event.key === "ArrowUp") {
        event.preventDefault();
        open("effort");
      }
    });
    effortTrigger.addEventListener("blur", (event) => {
      if (menu === "effort" && !popup.contains(event.relatedTarget)) close(false);
    });
    customInput.addEventListener("input", publish);
    renderFields();
  }

  window.ChorusAgentModelPicker = { mount };
})();
