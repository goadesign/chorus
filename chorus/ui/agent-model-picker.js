/* Let the dashboard choose an exact client, model, and supported effort. */
(function () {
  "use strict";

  function element(tag, className, label) {
    const node = document.createElement(tag);
    node.className = className;
    if (label) node.textContent = label;
    return node;
  }

  // Mount once a destination offers at least one client. The picker owns
  // the temporary selection and reports null while a custom ID is empty.
  function mount(host, clients, onChange) {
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

    const effortField = element("label", "agent-model-field agent-model-effort");
    const effortSelect = element("select", "agent-model-effort-select");
    effortField.append(element("span", "agent-model-label", "Effort"), effortSelect);
    const customField = element("label", "agent-model-field agent-model-custom");
    const customInput = element("input", "agent-model-custom-input");
    customInput.type = "text";
    customInput.autocomplete = "off";
    customInput.spellcheck = false;
    customField.append(element("span", "agent-model-label", "Custom model ID"), customInput);
    fields.append(modelField, popup, effortField, customField);
    host.append(fields);

    let effort = null;
    let visible = [];
    let active = -1;

    const groups = clients.map((client) => {
      const options = [
        { id: null, label: "Default model", efforts: client.defaultEfforts },
        ...client.models,
      ];
      if (client.customModel) {
        options.push({ id: null, label: "Custom model ID…", efforts: [], custom: true });
      }
      return options.map((option) => ({ ...option, client }));
    });
    let selection = groups[0][0];

    function publish() {
      const model = selection.custom ? customInput.value.trim() : selection.id;
      onChange(selection.custom && !model ? null : { client: selection.client.id, model, effort });
    }

    function renderFields() {
      const label = selection.client.label + " · " + selection.label;
      trigger.textContent = label;
      trigger.setAttribute("aria-label", "Model: " + label);
      customField.hidden = !selection.custom;
      effortField.hidden = selection.efforts.length === 0;
      const defaultEffort = element("option", "", "Default");
      defaultEffort.value = "";
      effortSelect.replaceChildren(defaultEffort, ...selection.efforts.map((value) => {
        const option = element("option", "", value[0].toUpperCase() + value.slice(1));
        option.value = value;
        return option;
      }));
      effortSelect.value = effort ?? "";
      publish();
    }

    function close(refocus) {
      popup.hidden = true;
      trigger.setAttribute("aria-expanded", "false");
      search.setAttribute("aria-expanded", "false");
      search.removeAttribute("aria-activedescendant");
      if (refocus) trigger.focus({ preventScroll: true });
    }

    function choose(option) {
      if (selection.client !== option.client || !option.efforts.includes(effort)) effort = null;
      if (selection !== option) customInput.value = "";
      selection = option;
      close(false);
      renderFields();
      (option.custom ? customInput : trigger).focus({ preventScroll: true });
    }

    // Scroll only the list. Moving focus through models must never scroll the
    // conversation, even when the popup is inside a scrollable dialog.
    function activate(index) {
      visible[active]?.row.classList.remove("is-active");
      active = index;
      const match = visible[active];
      if (!match) {
        search.removeAttribute("aria-activedescendant");
        return;
      }
      const { row } = match;
      row.classList.add("is-active");
      search.setAttribute("aria-activedescendant", row.id);
      const { top, bottom } = row.getBoundingClientRect();
      const start = list.getBoundingClientRect().top;
      const end = start + list.clientHeight;
      if (top < start) list.scrollTop += top - start;
      else if (bottom > end) list.scrollTop += bottom - end;
    }

    function renderOptions(preferSelection) {
      const terms = search.value.toLowerCase().trim().split(/\s+/).filter(Boolean);
      visible = [];
      active = -1;
      list.replaceChildren();
      for (const group of groups) {
        const matches = group.filter((option) => {
          const text = [option.client.label, option.label, option.id].join(" ").toLowerCase();
          return terms.every((term) => text.includes(term));
        });
        if (matches.length === 0) continue;
        const section = element("div", "agent-model-group");
        section.setAttribute("role", "group");
        section.setAttribute("aria-label", matches[0].client.label);
        const heading = element("div", "agent-model-group-label", matches[0].client.label);
        heading.setAttribute("aria-hidden", "true");
        section.append(heading);
        for (const option of matches) {
          const row = element("div", "agent-model-option", option.label);
          row.id = "agent-model-option-" + visible.length;
          row.setAttribute("role", "option");
          row.setAttribute("aria-selected", String(option === selection));
          row.addEventListener("mousedown", (event) => event.preventDefault());
          row.addEventListener("click", () => choose(option));
          section.append(row);
          visible.push({ option, row });
        }
        list.append(section);
      }
      empty.textContent = visible.length === 0 ? "No matching clients or models." : "";
      list.scrollTop = 0;
      const selected = preferSelection ? visible.findIndex(({ option }) => option === selection) : -1;
      activate(Math.max(0, selected));
    }

    function open() {
      popup.hidden = false;
      trigger.setAttribute("aria-expanded", "true");
      search.setAttribute("aria-expanded", "true");
      search.value = "";
      renderOptions(true);
      search.focus({ preventScroll: true });
    }

    trigger.addEventListener("click", () => {
      if (popup.hidden) open();
      else close(true);
    });
    trigger.addEventListener("mousedown", (event) => {
      if (!popup.hidden) event.preventDefault();
    });
    trigger.addEventListener("keydown", (event) => {
      if (popup.hidden && event.key === "ArrowDown") {
        event.preventDefault();
        open();
      }
    });
    popup.addEventListener("focusout", (event) => {
      if (!popup.contains(event.relatedTarget)) close(false);
    });
    search.addEventListener("input", () => renderOptions(false));
    search.addEventListener("keydown", (event) => {
      if (event.isComposing) return;
      if (event.key === "Escape") {
        event.preventDefault();
        event.stopPropagation();
        close(true);
      } else if (event.key === "Enter") {
        event.preventDefault();
        if (visible[active]) choose(visible[active].option);
      } else if (event.key === "ArrowDown" || event.key === "ArrowUp") {
        event.preventDefault();
        const step = event.key === "ArrowDown" ? 1 : -1;
        activate(Math.max(0, Math.min(visible.length - 1, active + step)));
      }
    });
    effortSelect.addEventListener("change", () => {
      effort = effortSelect.value || null;
      publish();
    });
    customInput.addEventListener("input", publish);
    renderFields();
  }

  window.ChorusAgentModelPicker = { mount };
})();
